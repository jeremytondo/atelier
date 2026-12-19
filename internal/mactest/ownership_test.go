package mactest

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testclient"
)

func TestReplacementStopsValidation(t *testing.T) {
	for _, tc := range []struct{ stage, replace, forbidden string }{
		{"clone", ".", "set probe"},
		{"clone", "vms", "set probe"},
		{"clone", "vms/source", "set probe"},
		{"clone", "vms/probe", "set probe"},
		{"set", "vms/probe", "run --net-fd"},
		{"aqua", "vms/probe", "/usr/bin/sw_vers"},
	} {
		t.Run(tc.stage+"-"+tc.replace, func(t *testing.T) {
			h, c, p, _ := fixture(t)
			parent := filepath.Dir(h.workspace)
			pause := filepath.Join(parent, "pause-"+tc.stage)
			write(t, pause, "")
			id := testclient.StartJob(t, c, validate, p)
			testutil.WaitFor(t, 3*time.Second, func() bool { return !absent(filepath.Join(parent, "paused")) })
			path := filepath.Join(h.workspace, tc.replace)
			if err := os.Rename(path, filepath.Join(parent, "moved")); err != nil {
				t.Fatal(err)
			}
			// Supply valid-looking paths for a stale path-based implementation.
			source := filepath.Join(h.workspace, "vms/source")
			foreignSource := tc.stage == "clone" && tc.replace != "vms/probe"
			if foreignSource {
				write(t, source, "foreign")
			}
			if tc.replace == "vms/probe" {
				for _, name := range []string{"config.json", "disk.img", "nvram.bin"} {
					write(t, filepath.Join(path, name), "foreign")
				}
			}
			marker := filepath.Join(h.workspace, "vms/probe/foreign")
			write(t, marker, "untouched")
			if err := os.Remove(pause); err != nil {
				t.Fatal(err)
			}
			snap := testclient.Wait(t, c, id)
			calls, err := os.ReadFile(filepath.Join(parent, "calls"))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(calls), tc.forbidden) || absent(marker) || foreignSource && absent(source) {
				t.Errorf("foreign files touched or commands continued: marker missing=%t source missing=%t, calls:\n%s", absent(marker), absent(source), calls)
			}
			var r result
			if snap.State != job.Failed || json.Unmarshal(snap.Result, &r) != nil || r.Clean {
				t.Errorf("unverified cleanup: %s %s", snap.State, snap.Result)
			}
		})
	}
}

func TestStatusDoesNotReserveSlot(t *testing.T) {
	h, c, p, _ := fixture(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var probes atomic.Int32
	original := h.verify
	h.verify = func(ctx context.Context, path string) bool {
		probes.Add(1)
		select {
		case <-entered:
		default:
			close(entered)
		}
		select {
		case <-release:
		case <-ctx.Done():
			return false
		}
		return original(ctx, path)
	}
	type reply struct {
		raw json.RawMessage
		err error
	}
	call := func(method, args string) <-chan reply {
		ch := make(chan reply, 1)
		go func() { raw, err := c.Call(t.Context(), method, json.RawMessage(args)); ch <- reply{raw, err} }()
		return ch
	}
	first := call("mac_test.status", "{}")
	select {
	case <-entered:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("status did not enter verification")
	}
	second := call("mac_test.status", "{}")
	select {
	case res := <-second:
		close(release)
		t.Fatalf("status returned while first probe was running: %s %v", res.raw, res.err)
	case <-time.After(50 * time.Millisecond):
	}
	start := call(validate, p)
	select {
	case res := <-start:
		close(release)
		t.Fatalf("start returned while only status was running: %s %v", res.raw, res.err)
	case <-time.After(100 * time.Millisecond):
		close(release)
	}
	if res := <-first; res.err != nil || !strings.Contains(string(res.raw), `"ready_to_validate":true`) {
		t.Fatalf("first status: %+v", res)
	}
	res := <-start
	var snap job.Snapshot
	if res.err != nil || json.Unmarshal(res.raw, &snap) != nil {
		t.Fatalf("start: %s %v", res.raw, res.err)
	}
	if res := <-second; res.err != nil || !strings.Contains(string(res.raw), `"ready_to_validate":true`) || probes.Load() != 2 {
		t.Fatalf("expected shared status and one start preflight, got %d probes, %s %v", probes.Load(), res.raw, res.err)
	}
	if got := testclient.Wait(t, c, snap.JobID); got.State != job.Succeeded {
		t.Fatal(got)
	}
}

// fcntl record locks only conflict across processes. Hold the same write
// lock Tart takes until the parent closes stdin.
func TestBaseLockHelper(t *testing.T) {
	mode := os.Getenv("ATELIER_TEST_BASE_LOCK")
	if mode == "" {
		t.Skip("subprocess only")
	}
	f, err := os.OpenFile("config.json", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	err = unix.FcntlFlock(f.Fd(), unix.F_SETLK, &unix.Flock_t{Type: unix.F_WRLCK})
	if mode == "blocked" {
		if err != unix.EAGAIN && err != unix.EACCES {
			t.Fatalf("expected held read lock, got %v", err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout.WriteString("L")
	io.Copy(io.Discard, os.Stdin)
}

func TestExternalBaseLock(t *testing.T) {
	h, c, p, _ := fixture(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	helper := func(mode string) *exec.Cmd {
		cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestBaseLockHelper$")
		cmd.Dir = filepath.Join(h.home, ".tart/vms/golden")
		cmd.Env = []string{"HOME=" + h.home, "ATELIER_TEST_BASE_LOCK=" + mode, "GORACE=atexit_sleep_ms=0"}
		return cmd
	}
	holder := helper("hold")
	release, err := holder.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	ready, err := holder.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	unlock := sync.OnceFunc(func() {
		release.Close()
		if err := holder.Wait(); err != nil {
			t.Errorf("lock helper: %v", err)
		}
	})
	defer unlock()
	var b [1]byte
	if _, err := io.ReadFull(ready, b[:]); err != nil || b[0] != 'L' {
		t.Fatal("lock helper did not signal readiness")
	}
	raw, e := testclient.Call(t, c, "mac_test.status", "")
	if e != nil || !strings.Contains(string(raw), `"ready_to_validate":false`) {
		t.Fatalf("locked status %s %v", raw, e)
	}
	if _, err := testclient.Call(t, c, validate, p); err == nil || err.Data.Code != rpc.CodeUnavailable || !absent(h.workspace) {
		t.Fatalf("accepted locked base: %v", err)
	}
	unlock()

	pause := filepath.Join(h.home, ".tart/pause-clone")
	write(t, pause, "")
	id := testclient.StartJob(t, c, validate, p)
	testutil.WaitFor(t, 3*time.Second, func() bool { return !absent(filepath.Join(h.home, ".tart/paused")) })
	raw, e = testclient.Call(t, c, "mac_test.status", "")
	if e != nil || !strings.Contains(string(raw), `"busy":true`) {
		t.Fatalf("active status %s %v", raw, e)
	}
	if out, err := helper("blocked").CombinedOutput(); err != nil {
		t.Fatalf("lost lock during clone: %v %s", err, out)
	}
	if err := os.Remove(pause); err != nil {
		t.Fatal(err)
	}
	if got := testclient.Wait(t, c, id); got.State != job.Succeeded {
		t.Fatal(got)
	}
	if out, err := helper("hold").CombinedOutput(); err != nil {
		t.Fatalf("base still locked: %v %s", err, out)
	}
}

func TestLinkedCloneRejected(t *testing.T) {
	for _, name := range []string{"config.json", "disk.img", "nvram.bin"} {
		t.Run(name, func(t *testing.T) {
			h, c, p, _ := fixture(t)
			parent := filepath.Dir(h.workspace)
			pause := filepath.Join(parent, "pause-clone")
			write(t, pause, "")
			id := testclient.StartJob(t, c, validate, p)
			testutil.WaitFor(t, 3*time.Second, func() bool { return !absent(filepath.Join(parent, "paused")) })
			path := filepath.Join(h.workspace, "vms/probe", name)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(filepath.Join(parent, "vms/golden", name), path); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(pause); err != nil {
				t.Fatal(err)
			}
			snap := testclient.Wait(t, c, id)
			calls, err := os.ReadFile(filepath.Join(parent, "calls"))
			if err != nil || string(calls) != "clone source probe\n" || snap.State != job.Failed || absent(path) || !strings.Contains(string(snap.Result), `"failed":"clone"`) {
				t.Fatalf("unsafe clone: %s %s %v", calls, snap.Result, err)
			}
		})
	}
}

func TestUnsafeBaseOrPolicy(t *testing.T) {
	for _, bad := range []string{"config.json", "disk.img", "nvram.bin", "base", "malformed", "linux", "manifest.json", "overlay.asif", "linked policy", "empty id"} {
		t.Run(bad, func(t *testing.T) {
			h, c, p, _ := fixture(t)
			base := filepath.Join(h.home, ".tart/vms/golden")
			policy := filepath.Join(h.home, ".config/atelier/mac-test.json")
			code := rpc.CodeUnavailable
			switch bad {
			case "linked policy":
				if err := os.Link(policy, policy+".link"); err != nil {
					t.Fatal(err)
				}
				code = rpc.CodeRefused
			case "empty id":
				h.id = ""
				p = `{"host_id":""}`
				write(t, policy, `{"host_id":"","base":"golden"}`)
				code = rpc.CodeRefused
			case "malformed":
				write(t, filepath.Join(base, "config.json"), "{")
			case "linux":
				write(t, filepath.Join(base, "config.json"), `{"os":"linux"}`)
			case "manifest.json", "overlay.asif":
				write(t, filepath.Join(base, bad), "")
			default:
				path := base
				if bad != "base" {
					path = filepath.Join(base, bad)
				}
				if err := os.Rename(path, path+".real"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(path+".real", path); err != nil {
					t.Fatal(err)
				}
			}
			raw, e := testclient.Call(t, c, "mac_test.status", "")
			if e != nil || !strings.Contains(string(raw), `"ready_to_validate":false`) {
				t.Fatalf("status %s %v", raw, e)
			}
			if _, err := testclient.Call(t, c, validate, p); err == nil || err.Data.Code != code || !absent(h.workspace) {
				t.Fatalf("unsafe admission: %v", err)
			}
		})
	}
}

func TestPollDeadlineBoundsProbe(t *testing.T) {
	if poll(t.Context(), 30*time.Millisecond, func(ctx context.Context) bool {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > 30*time.Millisecond {
			t.Fatal("probe lacks poll deadline")
		}
		<-ctx.Done()
		return true
	}) {
		t.Fatal("accepted late probe")
	}
}
