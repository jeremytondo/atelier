package mactest

import (
	"bytes"
	"context"
	"encoding/json"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testclient"
)

func waitReady(t *testing.T, c *client.Client, ref sessionRef, next int) result {
	t.Helper()
	var r result
	testutil.WaitFor(t, 20*time.Second, func() bool {
		raw, err := testclient.Call(t, c, "job.get", encode(job.GetParams{JobID: ref.SessionID}))
		var snap job.Snapshot
		r = result{}
		if err != nil || json.Unmarshal(raw, &snap) != nil || snap.HostID != ref.HostID || snap.Done() || json.Unmarshal(snap.Result, &r) != nil || r.Session == nil || strings.Contains(string(raw), "sensitive-") {
			t.Fatalf("session: %s %v", raw, err)
		}
		return r.Session.Ready && r.Session.Next == next
	})
	return r
}
func action(t *testing.T, c *client.Client, method string, p any) receipt {
	t.Helper()
	raw, err := testclient.Call(t, c, "mac_test."+method, encode(p))
	var reply receipt
	if err != nil || json.Unmarshal(raw, &reply) != nil || reply.Sequence < 1 {
		t.Fatalf("%s: %s %v", method, raw, err)
	}
	return reply
}
func (f *pullTest) stopReady(t *testing.T, id string) {
	t.Helper()
	ref := sessionRef{f.id, id}
	waitReady(t, f.c, ref, 1)
	if action(t, f.c, "stop", actionParams{ref, 1}).Outcome != "stopping" {
		t.Fatal("stop")
	}
}

func evidenceFile(t *testing.T, c *client.Client, ref sessionRef, name string) []byte {
	t.Helper()
	var b []byte
	for {
		raw, err := testclient.Call(t, c, "mac_test.read", encode(readParams{ref, name, int64(len(b))}))
		var part chunk
		if err != nil || json.Unmarshal(raw, &part) != nil || len(part.Data) == 0 || len(raw) >= 1<<20 {
			t.Fatalf("read: %v", err)
		}
		b = append(b, part.Data...)
		if int64(len(b)) == part.Size {
			return b
		}
	}
}

func TestInteractiveGuest(t *testing.T) {
	f, p := appFixture(t)
	id := testclient.StartJob(t, f.c, run, encode(p))
	ref := sessionRef{f.id, id}
	r := waitReady(t, f.c, ref, 1)
	if r.Session.PID != 123 || r.Session.Start != "100" ||
		r.VerifiedArtifact == nil || *r.VerifiedArtifact != p.Artifact || r.DeveloperIDAssessment != "accepted" ||
		r.Network != standard || r.Permissions != clean || r.Image != p.Image || time.Until(r.Session.Expires) <= 0 || r.Clean || len(r.Session.Screenshots) != 1 {
		t.Fatal(encode(r))
	}
	if _, err := png.Decode(bytes.NewReader(evidenceFile(t, f.c, ref, "guest-01.png"))); err != nil {
		t.Fatal(err)
	}
	a := actionParams{ref, 1}
	for name, params := range map[string]any{
		run: p, "mac_test.exec": execParams{actionParams: a, Argv: []string{"true"}},
		"mac_test.capture": a, "mac_test.stop": a,
	} {
		for _, revision := range [][]string{nil, {"9"}, {"10"}, {"11"}} {
			ctx := rpc.WithClientRevision(t.Context(), revision)
			if _, err := f.reg.Call(ctx, name, json.RawMessage(encode(params))); err == nil || rpc.AsError(err).Data.Code != rpc.CodeNotSupported {
				t.Fatalf("%s without a compatible revision: %v", name, err)
			}
		}
	}
	for _, bad := range []execParams{
		{actionParams: a},
		{actionParams: a, Argv: []string{"a\x00b"}},
		{actionParams: a, Argv: []string{"cat"}, Stdin: "a", StdinBase64: []byte("b")},
		{actionParams: a, Argv: []string{"cat"}, Stdin: strings.Repeat("x", streamLimit+1)},
		{actionParams: actionParams{ref, 2}, Argv: []string{"false"}},
		{actionParams: actionParams{sessionRef{"wrong", id}, 1}, Argv: []string{"false"}},
		{actionParams: actionParams{sessionRef{f.id, "stale"}, 1}, Argv: []string{"false"}},
	} {
		if _, err := testclient.Call(t, f.c, "mac_test.exec", encode(bad)); err == nil {
			t.Fatal("accepted invalid command")
		}
	}
	if !absent(filepath.Join(f.root, "fake/dispatched")) {
		t.Fatal("unexpected dispatch")
	}
	args := []string{"/bin/sh", "-c", `printf '<%s>' "$@"; cat; printf 'sensitive-stderr\n' >&2; exit 7`, "test", "", "--help", "--net-fd=4", "$(touch injected)", "a b\n'雪\n"}
	q := execParams{actionParams: a, Argv: args, Stdin: "sensitive-stdin\n\x00end"}
	failed := action(t, f.c, "exec", q)
	if failed.Outcome != "exited" || failed.ExitCode == nil || *failed.ExitCode != 7 ||
		failed.Stdout != "<"+strings.Join(args[4:], "><")+">"+q.Stdin || failed.Stderr != "sensitive-stderr\n" || !absent(filepath.Join(f.root, "fake/injected")) {
		t.Fatalf("%+v", failed)
	}
	if _, err := testclient.Call(t, f.c, "mac_test.exec", encode(q)); err == nil {
		t.Fatal("accepted replay")
	}
	a.Sequence++
	input := []byte{0xff, 0, 1, 2, 10}
	ok := action(t, f.c, "exec", execParams{actionParams: a, Argv: []string{"/bin/cat"}, StdinBase64: input})
	if ok.Outcome != "exited" || *ok.ExitCode != 0 || !bytes.Equal(ok.StdoutBase64, input) || ok.Stderr != "" {
		t.Fatalf("%+v", ok)
	}
	a.Sequence++
	large := action(t, f.c, "exec", execParams{actionParams: a, Argv: []string{"/bin/sh", "-s"}, Stdin: "head -c 600000 /dev/zero; head -c 600000 /dev/zero >&2\n"})
	if !large.StdoutTruncated || !large.StderrTruncated || len(large.StdoutBase64) != streamLimit || len(large.StderrBase64) != streamLimit || *large.ExitCode != 0 {
		t.Fatal("incorrect stream bounds")
	}
	if got := evidenceFile(t, f.c, ref, large.File); string(got) != encode(large)+"\n" {
		t.Fatal("chunked receipt mismatch")
	}
	a.Sequence++
	// A program inspecting stdin from offset zero must see only the
	// requested bytes. The argv envelope must not turn empty stdin nonempty.
	empty := action(t, f.c, "exec", execParams{actionParams: a, Argv: []string{"/bin/sh", "-c", "test ! -s /dev/stdin"}})
	if empty.Outcome != "exited" || *empty.ExitCode != 0 {
		t.Fatalf("empty stdin exposed framing: %+v", empty)
	}
	a.Sequence++
	shot := action(t, f.c, "capture", a)
	if shot.Outcome != "captured" || shot.File != "guest-02.png" {
		t.Fatal(shot)
	}
	a.Sequence++
	action(t, f.c, "stop", a)
	snap, r := f.waitSession(t, id)
	if snap.State != job.Succeeded || !r.Clean || r.Session.Ready || !absent(f.workspace) {
		t.Fatal(string(snap.Result))
	}
	f.checkExport(t, snap)
	// Staging may have been removed after the verified installation.
	if err := os.Rename(filepath.Join(f.home, "atelier-mac-test/apps"), filepath.Join(f.home, "old-apps")); err != nil {
		t.Fatal(err)
	}
	if got := evidenceFile(t, f.c, ref, failed.File); string(got) != encode(failed)+"\n" {
		t.Fatal("retained receipt mismatch")
	}
	if _, err := png.Decode(bytes.NewReader(evidenceFile(t, f.c, ref, shot.File))); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"../result.json", "command-005.json", "guest-03.png"} {
		if _, e := testclient.Call(t, f.c, "mac_test.read", encode(readParams{ref, name, 0})); e == nil {
			t.Fatal("unpublished evidence")
		}
	}
	if _, err := testclient.Call(t, f.c, "mac_test.exec", encode(q)); err == nil {
		t.Fatal("accepted stale command")
	}
	log := checkNoReplay(t, f.root)
	if strings.Contains(log, "sensitive-") || strings.Contains(log, "--net-fd=4") || strings.Count(log, "exec -i probe /bin/bash") != 4 {
		t.Fatal("leaked argv or duplicate execution")
	}
}

func TestCommandReceiptWriteFailure(t *testing.T) {
	f, p := appFixture(t)
	id := testclient.StartJob(t, f.c, run, encode(p))
	ref := sessionRef{f.id, id}
	waitReady(t, f.c, ref, 1)
	// An existing file must neither be replaced nor published as our receipt.
	name := "command-001.json"
	path := filepath.Join(f.home, "atelier-mac-test/evidence", id, name)
	write(t, path, "preserve")
	reply := action(t, f.c, "exec", execParams{actionParams: actionParams{ref, 1}, Argv: []string{"/bin/echo", "once"}})
	if reply.File != "" || reply.Outcome != "exited" || reply.ExitCode == nil || *reply.ExitCode != 0 || reply.Stdout != "once\n" {
		t.Fatalf("lost command result: %+v", reply)
	}
	snap, r := f.waitSession(t, id)
	if snap.State != job.Failed || !r.Clean || r.Failed != "export_command" || r.Session.Last.Outcome != "exited" || len(r.Session.Commands) != 0 {
		t.Fatal(string(snap.Result))
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "preserve" {
		t.Fatal("replaced existing file")
	}
	if _, err := testclient.Call(t, f.c, "mac_test.read", encode(readParams{ref, name, 0})); err == nil {
		t.Fatal("published unrelated receipt")
	}
}

func TestLostInteractiveReply(t *testing.T) {
	f, p := appFixture(t)
	id := testclient.StartJob(t, f.c, run, encode(p))
	ref := sessionRef{f.id, id}
	waitReady(t, f.c, ref, 1)
	pause := filepath.Join(f.root, "pause-command")
	write(t, pause, "")
	q := execParams{actionParams: actionParams{ref, 1}, Argv: []string{"/bin/sh", "-c", "echo once >> effect; echo sensitive-result"}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := f.c.Call(ctx, "mac_test.exec", json.RawMessage(encode(q))); done <- err }()
	testutil.WaitFor(t, 3*time.Second, func() bool { return !absent(filepath.Join(f.root, "paused")) })
	cancel()
	if <-done == nil {
		t.Fatal("reply not lost")
	}
	f.c.Close()
	if _, err := testclient.Call(t, f.c, "mac_test.exec", encode(q)); err == nil || err.Data.Code != rpc.CodeRefused {
		t.Fatal("accepted duplicate while pending")
	}
	if err := os.Remove(pause); err != nil {
		t.Fatal(err)
	}
	r := waitReady(t, f.c, ref, 2)
	if r.Session.Last.Outcome != "exited" || !bytes.Contains(evidenceFile(t, f.c, ref, r.Session.Last.File), []byte("sensitive-result")) {
		t.Fatal("missing reply")
	}
	if _, err := testclient.Call(t, f.c, "mac_test.exec", encode(q)); err == nil {
		t.Fatal("replay")
	}
	action(t, f.c, "stop", actionParams{ref, 2})
	_, r = f.waitSession(t, id)
	if b, _ := os.ReadFile(filepath.Join(f.root, "fake/effect")); string(b) != "once\n" || !r.Clean {
		t.Fatal("duplicate or lost effect")
	}
}

func TestInteractiveTransportFailure(t *testing.T) {
	for _, flag := range []string{"short-input", "lost-command", "failed-transport", "cancel", "expire"} {
		t.Run(flag, func(t *testing.T) {
			f, p := appFixture(t)
			if flag == "expire" {
				p.TimeoutSeconds = 5
			}
			ref := sessionRef{f.id, testclient.StartJob(t, f.c, run, encode(p))}
			waitReady(t, f.c, ref, 1)
			if flag == "cancel" || flag == "expire" {
				write(t, filepath.Join(f.root, "pause-command"), "")
			} else {
				write(t, filepath.Join(f.root, flag), "")
			}
			q := execParams{actionParams: actionParams{ref, 1}, Argv: []string{"/bin/sh", "-s"}, Stdin: "touch effect\n"}
			done := make(chan json.RawMessage, 1)
			go func() { raw, _ := f.c.Call(t.Context(), "mac_test.exec", json.RawMessage(encode(q))); done <- raw }()
			if flag == "cancel" {
				testutil.WaitFor(t, 3*time.Second, func() bool { return !absent(filepath.Join(f.root, "paused")) })
				if _, err := testclient.Call(t, f.c, "job.cancel", encode(job.CancelParams{JobID: ref.SessionID})); err != nil {
					t.Fatal(err)
				}
			}
			want, state := "unknown", job.Failed
			if flag == "cancel" {
				state = job.Canceled
			}
			if flag == "short-input" {
				want, state = "transport_error", job.Succeeded
			}
			var reply receipt
			if raw := <-done; json.Unmarshal(raw, &reply) != nil || reply.Outcome != want || reply.ExitCode != nil || reply.Sequence != 1 {
				t.Fatalf("unexpected outcome: %s", raw)
			}
			if _, err := testclient.Call(t, f.c, "mac_test.exec", encode(q)); err == nil {
				t.Fatal("replayed command")
			}
			// The returned file must already be published, even during teardown.
			if reply.File == "" || string(evidenceFile(t, f.c, ref, reply.File)) != encode(reply)+"\n" {
				t.Fatal("returned an unreadable receipt")
			}
			if state == job.Succeeded {
				action(t, f.c, "stop", actionParams{ref, 2})
			}
			snap, r := f.waitSession(t, ref.SessionID)
			if flag == "expire" && (!r.Session.Expired || r.Failed != "session_expired" || r.Session.Last.Outcome != "unknown") {
				t.Fatal(string(snap.Result))
			}
			if snap.State != state || !r.Clean || !absent(f.workspace) || !absent(filepath.Join(f.root, "fake/effect")) || len(r.Session.Commands) != 1 {
				t.Fatalf("transport: %s %s", snap.State, snap.Result)
			}
		})
	}
}

// Block the next atomic jobs.json replacement, even under a privileged test
// runner. Only this fixture's private server uses the directory.
func (f *pullTest) blockCheckpoint(t *testing.T) {
	t.Helper()
	path := filepath.Join(filepath.Dir(f.c.Target().Socket), "jobs.json")
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
}

func TestInteractiveCheckpointFailure(t *testing.T) {
	for _, phase := range []string{"before_dispatch", "after_dispatch", "failed_capture"} {
		t.Run(phase, func(t *testing.T) {
			f, p := appFixture(t)
			ref := sessionRef{f.id, testclient.StartJob(t, f.c, run, encode(p))}
			waitReady(t, f.c, ref, 1)
			a := actionParams{ref, 1}
			method, params := "mac_test.exec", encode(execParams{actionParams: a, Argv: []string{"/bin/echo", "once"}})
			pause := filepath.Join(f.root, "pause-command")
			if phase == "failed_capture" {
				method, params = "mac_test.capture", encode(a)
				pause = filepath.Join(f.root, "pause-export")
				write(t, filepath.Join(f.root, "bad-capture"), "")
			}
			if phase == "before_dispatch" {
				f.blockCheckpoint(t)
			} else {
				write(t, pause, "")
				write(t, filepath.Join(f.root, "failed-transport"), "")
			}
			done := make(chan error, 1)
			go func() {
				raw, err := f.c.Call(t.Context(), method, json.RawMessage(params))
				if raw != nil {
					t.Errorf("uncheckpointed result: %s", raw)
				}
				done <- err
			}()
			if phase != "before_dispatch" {
				testutil.WaitFor(t, 10*time.Second, func() bool { return !absent(filepath.Join(f.root, "paused")) })
				f.blockCheckpoint(t)
				if err := os.Remove(pause); err != nil {
					t.Fatal(err)
				}
			}
			if err := <-done; err == nil || rpc.AsError(err).Data.Code != rpc.CodeUnavailable || strings.Contains(err.Error(), "command-001.json") {
				t.Fatalf("uncheckpointed reply: %v", err)
			}
			snap, r := f.waitSession(t, ref.SessionID)
			want, calls := "unknown", ""
			if phase == "before_dispatch" {
				want = "transport_error"
			}
			if phase == "after_dispatch" {
				calls = "x"
			}
			dispatched, _ := os.ReadFile(filepath.Join(f.root, "fake/dispatched"))
			if snap.State != job.Failed || r.Failed != "checkpoint" || !r.Clean || !absent(f.workspace) || r.Session.Ready ||
				r.Session.Last.Outcome != want || string(dispatched) != calls || len(r.Session.Screenshots) != 1 {
				t.Fatalf("%q dispatches: %s", dispatched, snap.Result)
			}
		})
	}
}

func TestFailedInteractiveCapture(t *testing.T) {
	f, p := appFixture(t)
	pause := filepath.Join(f.root, "pause-shutdown")
	write(t, pause, "")
	defer os.Remove(pause)
	ref := sessionRef{f.id, testclient.StartJob(t, f.c, run, encode(p))}
	waitReady(t, f.c, ref, 1)
	write(t, filepath.Join(f.root, "bad-capture"), "")
	if _, err := testclient.Call(t, f.c, "mac_test.capture", encode(actionParams{ref, 1})); err == nil || err.Data.Code != rpc.CodeUnavailable {
		t.Fatalf("capture: %v", err)
	}
	// Keep fake Tart alive so the final job result cannot mask a stale checkpoint.
	raw, err := testclient.Call(t, f.c, "job.get", encode(job.GetParams{JobID: ref.SessionID}))
	var snap job.Snapshot
	var r result
	if err != nil || json.Unmarshal(raw, &snap) != nil || snap.State != job.Running || json.Unmarshal(snap.Result, &r) != nil || r.Session.Ready || r.Session.Last == nil ||
		*r.Session.Last != (actionStatus{Sequence: 1, Outcome: "unknown"}) || len(r.Session.Screenshots) != 1 {
		t.Fatalf("capture checkpoint: %s %v", raw, err)
	}
	if err := os.Remove(pause); err != nil {
		t.Fatal(err)
	}
	snap, r = f.waitSession(t, ref.SessionID)
	if snap.State != job.Failed || r.Failed != "capture" || !r.Clean || !absent(f.workspace) {
		t.Fatal(string(snap.Result))
	}
	if _, err := testclient.Call(t, f.c, "mac_test.read", encode(readParams{ref, "guest-02.png", 0})); err == nil {
		t.Fatal("published a failed capture")
	}
}

func TestIdleSessionTartExit(t *testing.T) {
	f, p := appFixture(t)
	write(t, filepath.Join(f.root, "exit-run"), "")
	ref := sessionRef{f.id, testclient.StartJob(t, f.c, run, encode(p))}
	waitReady(t, f.c, ref, 1)
	write(t, filepath.Join(f.root, "exit-now"), "")
	snap, r := f.waitSession(t, ref.SessionID)
	if snap.State != job.Failed || !r.Clean || !absent(f.workspace) || r.Session.Ready || r.Session.Expired || r.TartExit == nil || *r.TartExit != 42 {
		t.Fatal(string(snap.Result))
	}
}

func TestIdleSessionExpiry(t *testing.T) {
	f, p := appFixture(t)
	p.TimeoutSeconds = 5
	pause := filepath.Join(f.root, "pause-shutdown")
	write(t, pause, "")
	defer os.Remove(pause)
	ref := sessionRef{f.id, testclient.StartJob(t, f.c, run, encode(p))}
	waitReady(t, f.c, ref, 1)
	testutil.WaitFor(t, 10*time.Second, func() bool { return !absent(filepath.Join(f.root, "paused")) })
	// A running job must stop advertising input before teardown finishes.
	testutil.WaitFor(t, 3*time.Second, func() bool {
		raw, err := testclient.Call(t, f.c, "job.get", encode(job.GetParams{JobID: ref.SessionID}))
		var snap job.Snapshot
		var r result
		if err != nil || json.Unmarshal(raw, &snap) != nil || snap.State != job.Running || json.Unmarshal(snap.Result, &r) != nil {
			t.Fatalf("teardown: %s %v", raw, err)
		}
		return !r.Session.Ready
	})
	if err := os.Remove(pause); err != nil {
		t.Fatal(err)
	}
	snap, r := f.waitSession(t, ref.SessionID)
	if snap.State != job.Failed || r.Failed != "session_expired" || !r.Session.Expired || !r.Clean || !absent(f.workspace) {
		t.Fatal(string(snap.Result))
	}
}

func TestCanceledCapture(t *testing.T) {
	f, p := appFixture(t)
	ref := sessionRef{f.id, testclient.StartJob(t, f.c, run, encode(p))}
	waitReady(t, f.c, ref, 1)
	write(t, filepath.Join(f.root, "pause-export"), "")
	done := make(chan error, 1)
	go func() {
		_, err := f.c.Call(t.Context(), "mac_test.capture", json.RawMessage(encode(actionParams{ref, 1})))
		done <- err
	}()
	testutil.WaitFor(t, 5*time.Second, func() bool { return !absent(filepath.Join(f.root, "paused")) })
	if _, err := testclient.Call(t, f.c, "job.cancel", encode(job.CancelParams{JobID: ref.SessionID})); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil || rpc.AsError(err).Data.Code != rpc.CodeUnavailable {
		t.Fatalf("interrupted capture: %v", err)
	}
	snap, r := f.waitSession(t, ref.SessionID)
	if snap.State != job.Canceled || r.Failed != "" || r.Session.Last.Outcome != "unknown" || len(r.Session.Screenshots) != 1 || !r.Clean {
		t.Fatal(string(snap.Result))
	}
}

func TestDiscardGuestOutput(t *testing.T) {
	f, p := appFixture(t)
	id := testclient.StartJob(t, f.c, run, encode(p))
	ref := sessionRef{f.id, id}
	waitReady(t, f.c, ref, 1)
	q := execParams{actionParams: actionParams{ref, 1}, Argv: []string{"/bin/sh", "-c", "test -s /dev/stdin || exit 9; cat | tee /dev/stderr; exit 7"}, Stdin: "sensitive-test-input", DiscardOutput: true}
	reply := action(t, f.c, "exec", q)
	want := receipt{Sequence: 1, Outcome: "exited", ExitCode: new(7), File: "command-001.json", OutputDiscarded: true}
	if encode(reply) != encode(want) || string(evidenceFile(t, f.c, ref, reply.File)) != encode(want)+"\n" {
		t.Fatal("unexpected private receipt")
	}
	waitReady(t, f.c, ref, 2)
	action(t, f.c, "stop", actionParams{ref, 2})
	done, r := f.waitSession(t, id)
	if done.State != job.Succeeded || !r.Clean || strings.Contains(encode(done), q.Stdin) || strings.Contains(checkNoReplay(t, f.root), q.Stdin) {
		t.Fatal("private input escaped")
	}
	f.checkExport(t, done)
}
