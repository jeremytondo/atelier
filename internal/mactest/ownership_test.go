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

// Copy tiny fixtures only. Pause with all three destination descriptors
// pinned so tests can swap names before the final clone returns.
func fakeClone(src *os.File, dst *os.Root, name string) (*os.File, error) {
	parent := filepath.Join(dst.Name(), "../../..")
	fail := !absent(filepath.Join(parent, "fail-clone"))
	pause := filepath.Join(parent, "pause-clone")
	if name == "disk.img" && fail && absent(pause) {
		return nil, unix.ENOTSUP
	}
	f, err := dst.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if _, err := io.Copy(f, io.NewSectionReader(src, 0, 1024)); err != nil {
		f.Close()
		return nil, err
	}
	if name == "disk.img" && !absent(pause) {
		if err := os.WriteFile(filepath.Join(parent, "paused"), nil, 0600); err != nil {
			f.Close()
			return nil, err
		}
		deadline := time.Now().Add(5 * time.Second)
		for !absent(pause) && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if fail {
			f.Close()
			return nil, unix.EIO
		}
	}
	return f, nil
}

func TestReplacementStopsValidation(t *testing.T) {
	for _, tc := range []struct{ stage, replace, forbidden string }{
		{"clone", ".", "set probe"},
		{"clone", "vms", "set probe"},
		{"clone", "tmp", "set probe"},
		{"clone", "../vms/golden", "set probe"},
		{"clone", "../vms/golden/config.json", "set probe"},
		{"clone", "../vms/golden/disk.img", "set probe"},
		{"clone", "../vms/golden/nvram.bin", "set probe"},
		{"fail-clone", "vms/probe", "set probe"},
		{"clone", "vms/probe", "set probe"},
		{"clone", "vms/probe/config.json", "set probe"},
		{"clone", "vms/probe/nvram.bin", "set probe"},
		{"clone", "vms/probe/disk.img", "set probe"},
		{"set", "vms/probe", "run --net-fd"},
		{"set", "vms/probe/config.json", "run --net-fd"},
		{"aqua", "vms/probe", "/usr/bin/sw_vers"},
	} {
		t.Run(tc.stage+"-"+tc.replace, func(t *testing.T) {
			h, c, p, _ := fixture(t)
			parent := filepath.Dir(h.workspace)
			if tc.stage == "fail-clone" {
				write(t, filepath.Join(parent, "fail-clone"), "")
			}
			pause := filepath.Join(parent, "pause-"+strings.TrimPrefix(tc.stage, "fail-"))
			write(t, pause, "")
			id := testclient.StartJob(t, c, validate, p)
			testutil.WaitFor(t, 3*time.Second, func() bool { return !absent(filepath.Join(parent, "paused")) })
			path := filepath.Join(h.workspace, tc.replace)
			if err := os.Rename(path, filepath.Join(parent, "moved")); err != nil {
				t.Fatal(err)
			}
			// A replacement has exactly the supported layout, with no marker file.
			names := []string{"config.json", "disk.img", "nvram.bin"}
			if filepath.Ext(path) != "" {
				names = []string{filepath.Base(path)}
				path = filepath.Dir(path)
			}
			for _, name := range names {
				write(t, filepath.Join(path, name), `{"os":"darwin","owner":"foreign"}`)
			}
			if err := os.Remove(pause); err != nil {
				t.Fatal(err)
			}
			snap := testclient.Wait(t, c, id)
			calls, err := os.ReadFile(filepath.Join(parent, "calls"))
			if err != nil && !os.IsNotExist(err) || strings.Contains(string(calls), tc.forbidden) {
				t.Errorf("commands continued: %s %v", calls, err)
			}
			for _, name := range names {
				data, err := os.ReadFile(filepath.Join(path, name))
				if err != nil || string(data) != `{"os":"darwin","owner":"foreign"}` {
					t.Errorf("foreign %s changed: %s %v", name, data, err)
				}
			}
			var r result
			if snap.State != job.Failed || json.Unmarshal(snap.Result, &r) != nil || r.Clean || r.CleanupError == "" || absent(h.workspace) {
				t.Errorf("unverified cleanup: %s %s", snap.State, snap.Result)
			}
		})
	}
}

func TestBaseReplacedBeforeClone(t *testing.T) {
	h, _, _, _ := fixture(t)
	path := filepath.Join(h.home, ".tart/vms/golden")
	base := lockBase(path)
	if base == nil {
		t.Fatal("could not pin base")
	}
	defer base.close()
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	for _, name := range vmNames {
		write(t, filepath.Join(path, name), `{"os":"darwin"}`)
	}
	h.cloneFile = func(*os.File, *os.Root, string) (*os.File, error) {
		t.Fatal("attempted a copy after the base moved")
		return nil, unix.EIO
	}
	if r, err := h.run(t.Context(), &job.Job{}, base, nil); err == nil || r.Clean || r.Failed != "clone" {
		t.Fatalf("accepted replacement base: %+v %v", r, err)
	}
}

func TestInterruptedCloneReleasesWorkspace(t *testing.T) {
	for _, stop := range []string{"before-vms", "config.json", "nvram.bin", "disk.img"} {
		t.Run(stop, func(t *testing.T) {
			h, c, p, _ := fixture(t)
			var r result
			if stop == "before-vms" {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				var err error
				r, err = h.run(ctx, &job.Job{}, nil, nil)
				if err == nil {
					t.Fatal("canceled run succeeded")
				}
			} else {
				var failed atomic.Bool
				h.cloneFile = func(src *os.File, dst *os.Root, name string) (*os.File, error) {
					if name == stop && failed.CompareAndSwap(false, true) {
						return nil, unix.ENOTSUP
					}
					return fakeClone(src, dst, name)
				}
				snap := testclient.Wait(t, c, testclient.StartJob(t, c, validate, p))
				if snap.State != job.Failed || json.Unmarshal(snap.Result, &r) != nil {
					t.Fatalf("unexpected job %s %s", snap.State, snap.Result)
				}
			}
			if r.Failed != "clone" || !r.Clean || !absent(h.workspace) || !absent(filepath.Join(h.home, ".tart/calls")) {
				t.Fatalf("incomplete cleanup %+v", r)
			}
			if retry := testclient.Wait(t, c, testclient.StartJob(t, c, validate, p)); retry.State != job.Succeeded || !absent(h.workspace) {
				t.Fatal(retry)
			}
		})
	}
}

func TestPolicyParentsAndTrustedVMStorage(t *testing.T) {
	h, c, p, _ := fixture(t)
	for _, part := range []string{".config", ".config/atelier", ".config/atelier/mac-test.json"} {
		path := filepath.Join(h.home, part)
		if err := os.Rename(path, path+".real"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path+".real", path); err != nil {
			t.Fatal(err)
		}
		if _, e := testclient.Call(t, c, validate, p); e == nil || e.Data.Code != rpc.CodeRefused {
			t.Fatalf("linked %s: %v", part, e)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".real", path); err != nil {
			t.Fatal(err)
		}
	}
	root := filepath.Join(h.home, ".tart/vms")
	if err := os.Rename(root, root+".real"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root+".real", root); err != nil {
		t.Fatal(err)
	}
	if got := testclient.Wait(t, c, testclient.StartJob(t, c, validate, p)); got.State != job.Succeeded {
		t.Fatal(got)
	}
}

func TestCloneErrorWithUnexpectedOutput(t *testing.T) {
	h, c, p, _ := fixture(t)
	h.cloneFile = func(_ *os.File, dst *os.Root, name string) (*os.File, error) {
		// A failed exclusive creation conveys no ownership.
		if err := os.WriteFile(filepath.Join(dst.Name(), name), []byte("foreign"), 0600); err != nil {
			return nil, err
		}
		return nil, unix.EEXIST
	}
	snap := testclient.Wait(t, c, testclient.StartJob(t, c, validate, p))
	data, err := os.ReadFile(filepath.Join(h.workspace, "vms/probe/config.json"))
	var r result
	if err != nil || string(data) != "foreign" || snap.State != job.Failed || json.Unmarshal(snap.Result, &r) != nil || r.Clean || r.Failed != "clone" || !absent(filepath.Join(h.home, ".tart/calls")) {
		t.Fatalf("unexpected output adopted: %s %v", snap.Result, err)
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
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := make(chan error, 1)
	go func() { _, err := h.status(ctx); first <- err }()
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
	// Losing the first caller must neither cancel the shared verification
	// nor claim the slot while the second caller is still waiting.
	cancel()
	select {
	case err := <-first:
		if err != context.Canceled {
			close(release)
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		close(release)
		t.Fatal("canceled caller still waiting")
	}
	start := call(validate, p)
	select {
	case res := <-start:
		close(release)
		t.Fatalf("start returned while only status was running: %s %v", res.raw, res.err)
	case <-time.After(100 * time.Millisecond):
		close(release)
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
			if !absent(filepath.Join(parent, "calls")) || snap.State != job.Failed || absent(path) || !strings.Contains(string(snap.Result), `"failed":"clone"`) {
				t.Fatalf("unsafe clone: %s", snap.Result)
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

func bindControlSocket(t *testing.T, sock string) {
	t.Helper()
	// Bind a short, private socket without listening or running a service.
	path := filepath.Join(testutil.SocketDir(t), "s")
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	err = unix.Bind(fd, &unix.SockaddrUnix{Name: path})
	unix.Close(fd)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, sock); err != nil {
		t.Fatal(err)
	}
}

func cloneFixture(t *testing.T, h *host, cancel context.CancelFunc) *workspace {
	t.Helper()
	base := lockBase(filepath.Join(h.home, ".tart/vms/golden"))
	if base == nil {
		t.Fatal("failed to lock base")
	}
	if err := os.MkdirAll(filepath.Join(h.workspace, "vms"), 0700); err != nil {
		t.Fatal(err)
	}
	dir, err := os.OpenRoot(h.workspace)
	if err != nil {
		t.Fatal(err)
	}
	vms, err := dir.OpenRoot("vms")
	if err != nil {
		t.Fatal(err)
	}
	w := &workspace{host: h, dir: dir, vms: vms, base: base, cancel: cancel}
	if !w.clone(t.Context()) {
		t.Fatal("clone failed")
	}
	return w
}

func TestCancelBetweenGuestProbes(t *testing.T) {
	for _, scenario := range []string{"between-probes", "replacement", "after-exit", "before-launch"} {
		t.Run(scenario, func(t *testing.T) {
			h, c, p, _ := fixture(t)
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			w := cloneFixture(t, h, stop)
			sock := filepath.Join(w.probe.dir.Name(), "control.sock")
			switch scenario {
			case "before-launch":
				bindControlSocket(t, sock)
			case "after-exit":
				write(t, filepath.Join(h.home, ".tart/fail-run"), "")
			}
			wait := w.boot(ctx, stop, false)
			if wait != nil {
				finish := sync.OnceFunc(func() { stop(); wait() })
				defer finish()
				if scenario == "after-exit" {
					// Cmd.Wait has returned, but the owner has not collected
					// the result yet. A first observation here is too late.
					select {
					case <-ctx.Done():
					case <-time.After(3 * time.Second):
						t.Fatal("run did not exit")
					}
				} else {
					// A probe returned before the socket appeared. No further
					// dispatch occurs between binding and cancellation.
					if _, ok := w.call(ctx, "exec", "probe", "/bin/launchctl", "managername"); !ok || w.socket != nil {
						t.Fatal("first probe did not complete without a socket")
					}
				}
				bindControlSocket(t, sock)
				if scenario == "after-exit" {
					// An in-flight guest command can return before finish.
					w.owned()
					if w.socket != nil {
						t.Fatal("adopted socket after process exit")
					}
				}
				if scenario == "replacement" {
					if !w.owned() || w.socket == nil {
						t.Fatal("original socket not observed")
					}
					if err := os.Rename(sock, sock+".old"); err != nil {
						t.Fatal(err)
					}
					bindControlSocket(t, sock)
				}
				finish()
			}
			clean := w.cleanup()
			w.base.close()
			if (wait == nil) != (scenario == "before-launch") {
				t.Fatal("unexpected boot result")
			}
			if scenario != "between-probes" {
				if clean || absent(sock) {
					t.Fatal("adopted foreign socket")
				}
				return
			}
			if !clean || !absent(h.workspace) {
				t.Fatal("canceled run left its workspace behind")
			}
			retry := testclient.Wait(t, c, testclient.StartJob(t, c, validate, p))
			if retry.State != job.Succeeded || !absent(h.workspace) {
				t.Fatalf("retry: %s %s", retry.State, retry.Result)
			}
		})
	}
}

func TestCleanupTracksRunSocket(t *testing.T) {
	for _, replace := range []bool{false, true} {
		h, c, p, _ := fixture(t)
		parent := filepath.Dir(h.workspace)
		pause := filepath.Join(parent, "pause-aqua")
		write(t, pause, "")
		id := testclient.StartJob(t, c, validate, p)
		testutil.WaitFor(t, 3*time.Second, func() bool { return !absent(filepath.Join(parent, "paused")) })
		sock := filepath.Join(h.workspace, "vms/probe/control.sock")
		bindControlSocket(t, sock)
		if replace {
			if err := os.Rename(sock, sock+".old"); err != nil {
				t.Fatal(err)
			}
			write(t, sock, "foreign")
		}
		if err := os.Remove(pause); err != nil {
			t.Fatal(err)
		}
		snap := testclient.Wait(t, c, id)
		var r result
		if err := json.Unmarshal(snap.Result, &r); err != nil {
			t.Fatal(err)
		}
		if replace {
			if snap.State != job.Failed || r.Clean || absent(sock) {
				t.Fatalf("removed replacement: %s", snap.Result)
			}
		} else if snap.State != job.Succeeded || !r.Clean || !absent(sock) {
			t.Fatalf("left owned socket: %s", snap.Result)
		}
	}
}

func TestFailedInterruptDoesNotAdoptSockets(t *testing.T) {
	h, _, _, _ := fixture(t)
	w := cloneFixture(t, h, func() {})
	defer w.base.close()
	w.jump = true
	cmd := exec.CommandContext(t.Context(), "/usr/bin/true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	dir := w.probe.dir.Name()
	for _, name := range []string{"control.sock", jumpSocket} {
		bindControlSocket(t, filepath.Join(dir, name))
	}
	var err error
	w.socket, w.vsock, err = w.interruptGuest(cmd.Process)
	if err == nil || w.socket != nil || w.vsock != nil || w.cleanup() || absent(filepath.Join(dir, jumpSocket)) || absent(filepath.Join(dir, "control.sock")) {
		t.Fatal("adopted late socket after failed interrupt")
	}
}
