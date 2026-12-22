package mactest

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testclient"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
)

// Model a process crash by restoring the exact running record into a new
// private server. No PID is trusted and no prior job is launched again.
func TestSessionRestart(t *testing.T) {
	for _, mode := range []string{"owned", "zip", "legacy", "atelier-console-", "atelier-preparation-", "unrecorded", "replacement", "socket", "vsock", "unrecorded-vsock", "foreign"} {
		t.Run(mode, func(t *testing.T) {
			f := sessionFixture(t)
			ts := testserver.Start(t)
			ts.Stop(t)
			snap := job.ExampleStart(run)
			if mode == "legacy" {
				snap = job.ExampleStart(legacyRun)
			}
			if mode == "zip" {
				snap = job.ExampleStart(attend)
				write(t, filepath.Join(f.root, requestDir, ".request-interrupted"), "preserve")
			}
			residue := strings.HasPrefix(mode, "atelier-")
			if residue {
				snap = job.ExampleStart(attend)
				write(t, filepath.Join(f.root, mode+"leftover", "private"), "preserve")
			}
			snap.HostID = ts.HostID()
			snap.StartedAt = time.Now().UTC()
			if err := os.MkdirAll(filepath.Join(f.workspace, "vms"), 0700); err != nil {
				t.Fatal(err)
			}
			d, err := os.OpenRoot(f.workspace)
			if err != nil {
				t.Fatal(err)
			}
			vms, err := d.OpenRoot("vms")
			if err != nil {
				t.Fatal(err)
			}
			base := lockBase(f.dest)
			if base == nil {
				t.Fatal("base")
			}
			w := &workspace{host: f.host, dir: d, vms: vms, base: base, cancel: func() {}}
			if !w.clone(t.Context()) {
				t.Fatal("clone")
			}
			s := &session{Ready: true, Last: &actionStatus{Sequence: 1, Outcome: "pending"}, Owner: fmt.Sprintf("%x", sha256.Sum256([]byte("mac_test.run:@self"))), Clone: w.binding(snap.JobID)}
			path := w.probe.dir.Name()
			s.Expires = time.Now().UTC().Add(-time.Second)
			if s.Clone == "" {
				t.Fatal("empty binding")
			}
			if mode == "unrecorded" {
				s.Clone = ""
			}
			if mode == "legacy" {
				s.Screenshots = []string{"guest-01.png"}
				write(t, filepath.Join(f.home, "atelier-mac-test/evidence", snap.JobID, "guest-01.png"), "legacy pixels")
			}
			if mode == "foreign" {
				write(t, filepath.Join(path, "foreign"), "preserve")
			}
			if mode == "vsock" || mode == "unrecorded-vsock" {
				snap.Kind = attend
				pin := demo("signed")
				p := preparation{ID: "pending", Clean: f.image, prepareParams: prepareParams{HostID: snap.HostID, Requirements: Requirements{"demo", []string{"accessibility"}}, AppName: pin.AppName, TeamID: pin.TeamID, BundleID: pin.BundleID, Artifact: &pin}}
				other := p
				other.ID, other.Image = "unrelated", "other"
				write(t, filepath.Join(f.home, ".config/atelier", recordFile), encode(records{HostID: snap.HostID, Requests: []preparation{other, p}}))
				cfg := policyFile{policy: policy{HostID: snap.HostID, SessionImage: f.image, Console: &consolePolicy{Nodes: []string{"nPhone"}, Jump: &jumpPolicy{pin.SHA256, f.image, pin.SHA256, pin.SHA256, pin.SHA256}, Projects: map[string]projectRule{p.Image: {p.AppName, p.TeamID, p.BundleID, p.Permissions, pin.SHA256}}}}, Sessions: new(true)}
				write(t, f.policyFile, encode(cfg))
				s.RequestBinding = p.binding()
				socket := filepath.Join(path, jumpSocket)
				bindControlSocket(t, socket)
				// Linux fixtures use ctime in place of APFS birth time. Capture
				// the directory binding after adding the socket in both cases.
				s.Clone = w.binding(snap.JobID)
				if mode == "vsock" {
					info, err := os.Lstat(socket)
					if err != nil {
						t.Fatal(err)
					}
					s.VSock = fingerprint(snap.JobID, info)
				}
			}
			if mode == "socket" {
				bindControlSocket(t, filepath.Join(path, "control.sock"))
			}
			if mode == "replacement" {
				if err := os.Rename(filepath.Join(path, "disk.img"), filepath.Join(f.root, "moved")); err != nil {
					t.Fatal(err)
				}
				write(t, filepath.Join(path, "disk.img"), "foreign")
			}
			w.probe.close()
			base.close()
			d.Close()
			vms.Close()
			for _, d := range w.scratch {
				d.Close()
			}
			snap.Result = json.RawMessage(encode(result{Session: s, Image: f.image}))
			write(t, filepath.Join(ts.Dir, "jobs.json"), encode([]job.Snapshot{snap}))
			h := &host{home: f.home, supported: true, verify: f.verify, capacity: f.capacity, cloneFile: fakeClone}
			ts = testserver.StartWith(t, testserver.Options{Dir: ts.Dir, Configure: h.register})
			raw, e := testclient.Call(t, testclient.New(t, ts), "job.get", encode(job.GetParams{JobID: snap.JobID}))
			var got job.Snapshot
			var r result
			clean := mode == "owned" || mode == "vsock" || mode == "legacy" || mode == "zip"
			if e != nil || json.Unmarshal(raw, &got) != nil || got.State != job.Unknown || json.Unmarshal(got.Result, &r) != nil || r.Clean != clean || r.Session.Ready || r.Session.Last.Outcome != "unknown" || absent(f.workspace) != (clean || residue) || (r.CleanupError == "") != clean || !absent(filepath.Join(f.root, "calls")) {
				t.Fatalf("restart %s %v", raw, e)
			}
			if mode == "vsock" || mode == "unrecorded-vsock" {
				raw, e := testclient.Call(t, testclient.New(t, ts), "mac_test.inventory", "{}")
				var inv inventory
				if e != nil || json.Unmarshal(raw, &inv) != nil || inv.Active || strings.Contains(inv.Recovery, "atelier-validation") == clean || len(inv.Pending) != 2 || inv.Pending[0].Failure != "" || inv.Pending[1].Failure != "interrupted" || inv.Pending[1].State != "retry" {
					t.Fatal("wrong interrupted request or workspace guidance", e)
				}
			}
			if mode == "legacy" && string(evidenceFile(t, testclient.New(t, ts), sessionRef{snap.HostID, snap.JobID}, "guest-01.png")) != "legacy pixels" {
				t.Fatal("legacy screenshot unavailable")
			}
			raw, e = testclient.Call(t, testclient.New(t, ts), "mac_test.status", "{}")
			var status status
			if e != nil || json.Unmarshal(raw, &status) != nil || (status.Recovery == "") != (clean && mode != "zip") || strings.Contains(string(raw), snap.JobID) || strings.Contains(string(raw), s.Owner) {
				t.Fatalf("recovery advice %s %v", raw, e)
			}
			if mode == "zip" && !strings.Contains(status.Recovery, requestDir) {
				t.Fatal("missing separate request recovery warning")
			}
			if residue {
				if !strings.Contains(r.CleanupError, mode) || !strings.Contains(status.Recovery, mode) || absent(filepath.Join(f.root, mode+"leftover", "private")) {
					t.Fatal("did not preserve and report residue")
				}
			} else if !clean {
				for _, name := range vmNames {
					if absent(filepath.Join(path, name)) {
						t.Fatal("removed uncertain member", name)
					}
				}
			}
		})
	}
}

func TestGuardInterruptedPoll(t *testing.T) {
	for _, tc := range []struct {
		name string
		n    int
		err  error
		want bool
	}{
		{"alive", 0, nil, true},
		{"closed", 1, nil, false},
		{"failed", -1, unix.EBADF, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			got := parentAlive(t.Context(), func() (int, error) {
				calls++
				if calls <= 2 {
					return -1, unix.EINTR
				}
				return tc.n, tc.err
			})
			if got != tc.want || calls != 3 {
				t.Fatalf("alive = %t after %d polls", got, calls)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	if parentAlive(ctx, func() (int, error) {
		if ctx.Err() != nil {
			t.Fatal("polled after cancellation")
		}
		cancel()
		return -1, unix.EINTR
	}) {
		t.Fatal("allowed launch after cancellation")
	}
}

func TestGuardParentLossBeforeLaunch(t *testing.T) {
	for _, phase := range []string{"before", "during", "just_verified"} {
		t.Run(phase, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			defer w.Close()
			if phase == "before" {
				w.Close()
			}
			cmd := exec.CommandContext(ctx, "/usr/bin/true")
			verify := func(probe context.Context, _ string) bool {
				if phase == "before" {
					t.Fatal("verification after parent loss")
				}
				w.Close()
				if phase == "during" {
					<-probe.Done()
					if probe.Err() != context.Canceled {
						t.Fatal("verification outlived parent")
					}
				}
				return true
			}
			if supervise(ctx, cancel, r, cmd, verify) == 0 || cmd.Process != nil {
				t.Fatal("child launched after parent loss")
			}
		})
	}
}

func TestGuardParentLoss(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	dir := t.TempDir()
	flag := filepath.Join(dir, "started")
	// Only a fixed fake child on a private pipe. exec preserves its PID.
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", `touch started; exec /bin/sleep 30`)
	cmd.Dir = dir
	done := make(chan int, 1)
	go func() { done <- supervise(ctx, cancel, r, cmd, func(context.Context, string) bool { return true }) }()
	testutil.WaitFor(t, 2*time.Second, func() bool { return !absent(flag) })
	w.Close()
	select {
	case <-done:
		if cmd.ProcessState == nil || cmd.ProcessState.Success() {
			t.Fatal("did not reap child")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("orphan after parent pipe closed")
	}
}

// Exercise descriptor inheritance and the fixed guard entry point with
// only the exact fake executable built by appFixture.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == GuardArg {
		os.Exit(guard(func(_ context.Context, path string) bool {
			data, err := os.ReadFile(path)
			return err == nil && strings.HasPrefix(string(data), fakePull) && strings.Contains(string(data), fakeActions)
		}))
	}
	os.Exit(m.Run())
}

func TestGuardedSession(t *testing.T) {
	f, p := appFixture(t)
	f.guard = true
	id := testclient.StartJob(t, f.c, run, encode(p))
	f.stopReady(t, id)
	snap, r := f.waitSession(t, id)
	if snap.State != job.Succeeded || !r.Clean || r.Session.Clone == "" || !absent(f.workspace) {
		t.Fatal(string(snap.Result))
	}
}

func TestGuardRejectsInvalidNetwork(t *testing.T) {
	f, _ := appFixture(t)
	probe := filepath.Join(f.workspace, "vms", "probe")
	if err := os.MkdirAll(probe, 0700); err != nil {
		t.Fatal(err)
	}
	lock, err := os.Open(probe)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	net, sink := discardNetwork()
	if net == nil {
		t.Fatal("discard socket")
	}
	defer net.Close()
	defer sink.Close()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, mode string
		files      []*os.File
	}{
		{"missing", "", []*os.File{lock}},
		{"unknown", "other", []*os.File{lock}},
		{"missing-offline", "", []*os.File{net, lock}},
		{"unknown-offline", "other", []*os.File{net, lock}},
		{"shifted-standard", "standard", []*os.File{net, lock}},
		{"shifted-offline", "offline", []*os.File{lock}},
		{"not-socket", "offline", []*os.File{lock, lock}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			defer w.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bin, GuardArg)
			cmd.Dir, cmd.Env, cmd.Stdin, cmd.ExtraFiles = f.workspace, tartEnv(f.workspace), r, tc.files
			if tc.mode != "" {
				cmd.Env = append(cmd.Env, guardNetwork+"="+tc.mode)
			}
			if err := cmd.Run(); err == nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 1 || !absent(filepath.Join(f.root, "calls")) {
				t.Fatalf("guard admitted invalid launch or failed unexpectedly: %v", err)
			}
		})
	}
}

func TestPreparationResidueDuringCleanSession(t *testing.T) {
	f, p := appFixture(t)
	write(t, filepath.Join(f.root, "atelier-preparation-leftover", "private"), "preserve")
	id := testclient.StartJob(t, f.c, run, encode(p))
	waitReady(t, f.c, sessionRef{f.id, id}, 1)
	inv := f.inventory(t)
	f.stopReady(t, id)
	f.waitSession(t, id)
	if !inv.Active || !strings.Contains(inv.Recovery, "atelier-preparation-") || strings.Contains(inv.Recovery, "atelier-validation") {
		t.Fatal("inventory must distinguish interrupted preparation from the active clean workspace")
	}
}

func TestRequestResidue(t *testing.T) {
	for _, name := range []string{".request-interrupted", "orphan.zip"} {
		t.Run(name, func(t *testing.T) {
			f, q := approvalFixture(t)
			req := f.prepareForTest(t, q, "needs_owner")
			statusAdvice := func() string {
				t.Helper()
				raw, e := testclient.Call(t, f.c, "mac_test.status", "{}")
				var st status
				if e != nil || json.Unmarshal(raw, &st) != nil || st.Busy {
					t.Fatal("status unavailable")
				}
				return st.Recovery
			}
			if f.inventory(t).Recovery != "" || statusAdvice() != "" {
				t.Fatal("false alarm on pinned copy")
			}
			path := filepath.Join(f.root, requestDir, name)
			write(t, path, "unexpected")
			inv := f.inventory(t)
			if len(inv.Pending) != 1 || inv.Pending[0].ID != req.ID {
				t.Fatal("changed request")
			}
			if b, e := os.ReadFile(path); e != nil || string(b) != "unexpected" {
				t.Fatal("lost residue")
			}
			for _, advice := range []string{inv.Recovery, statusAdvice()} {
				if !strings.Contains(advice, requestDir) || strings.Contains(advice, name) || strings.Contains(advice, req.ID) {
					t.Fatal("missing or unredacted ZIP residue warning")
				}
			}
		})
	}
}

func TestRequestResidueLinks(t *testing.T) {
	f, q := approvalFixture(t)
	req := f.prepareForTest(t, q, "needs_owner")
	dir := filepath.Join(f.root, requestDir)
	original := filepath.Join(dir, req.ID+".zip")
	saved := filepath.Join(f.root, "saved.zip")
	if os.Rename(original, saved) != nil || os.Symlink(saved, original) != nil {
		t.Fatal("fixture")
	}
	if !strings.Contains(f.inventory(t).Recovery, requestDir) {
		t.Fatal("followed linked member")
	}
	if os.Rename(dir, dir+".saved") != nil || os.Symlink(t.TempDir(), dir) != nil {
		t.Fatal("fixture")
	}
	if !strings.Contains(f.inventory(t).Recovery, requestDir) {
		t.Fatal("followed linked directory")
	}
	if data, e := os.ReadFile(saved); e != nil || string(data) != "signed" {
		t.Fatal("changed linked content")
	}
}
