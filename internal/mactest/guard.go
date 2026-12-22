package mactest

import (
	"context"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// The service cannot reap a child after a crash. Run Tart in a minimal
// copy of this executable that owns its process handle and watches a pipe
// held only by this service. No PID recovered from disk is ever signaled.
const guardNetwork = "ATELIER_GUARD_NETWORK"
const GuardArg = "__atelier_mac_test_guard"

func tartRun(ctx context.Context, bin, dir string, mode networkMode) *exec.Cmd {
	args := []string{"run"}
	if mode != standard {
		args = append(args, "--net-fd=3")
	}
	args = append(args, "--no-audio", "--no-clipboard")
	if mode != attendedMode {
		args = append(args, "--no-graphics")
	}
	if mode == jumpMode {
		args = append(args, "--no-usb-accessories", "--vsock-socket", "15900")
	}
	args = append(args, "probe")
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = tartEnv(dir)
	cmd.WaitDelay = 3 * time.Second
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	return cmd
}

func tartEnv(dir string) []string {
	return []string{"HOME=" + dir, systemPath, "TART_HOME=" + dir, "TART_NO_AUTO_PRUNE=1"}
}

// Guard is a private process entry point. It accepts no program, VM name
// or flags. The lock follows the optional discard socket. An unknown mode
// or a descriptor mismatch must fail before launching Tart.
func Guard() int { return guard(verifyTart) }

func guard(verify func(context.Context, string) bool) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	mode := networkMode(os.Getenv(guardNetwork))
	limit := 10 * time.Minute
	if mode == attendedMode || mode == jumpMode {
		limit = attendedLimit
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	dir, err := os.Getwd()
	if err != nil || filepath.Base(dir) != "atelier-validation" || filepath.Base(filepath.Dir(dir)) != ".tart" {
		return 1
	}
	var files []*os.File
	switch mode {
	case offline, attendedMode, jumpMode:
		kind, err := unix.GetsockoptInt(3, unix.SOL_SOCKET, unix.SO_TYPE)
		if err != nil || kind != unix.SOCK_DGRAM {
			return 1
		}
		peer, err := unix.Getpeername(3)
		if _, ok := peer.(*unix.SockaddrUnix); err != nil || !ok {
			return 1
		}
		net := os.NewFile(3, "discard")
		if net == nil {
			return 1
		}
		defer net.Close()
		files = append(files, net)
	case standard:
	default:
		return 1
	}
	lockFD := 3 + len(files)
	lock := os.NewFile(uintptr(lockFD), "probe")
	if lock == nil {
		return 1
	}
	defer lock.Close()
	pinned, e := lock.Stat()
	current, err := os.Lstat(filepath.Join(dir, "vms/probe"))
	if err != nil || e != nil || !current.IsDir() || !os.SameFile(pinned, current) || unix.Flock(lockFD, unix.LOCK_EX|unix.LOCK_NB) != nil {
		return 1
	}
	bin := tartPath(filepath.Dir(filepath.Dir(dir)))
	cmd := tartRun(ctx, bin, dir, mode)
	cmd.ExtraFiles = append(files, lock)
	return supervise(ctx, cancel, os.Stdin, cmd, verify)
}

// A child exit (including codesign) can interrupt even a zero-timeout
// poll on macOS. Only an uninterrupted, quiet pipe permits launch.
func parentAlive(ctx context.Context, probe func() (int, error)) bool {
	for ctx.Err() == nil {
		n, err := probe()
		if err != unix.EINTR {
			return err == nil && n == 0 && ctx.Err() == nil
		}
	}
	return false
}

func supervise(ctx context.Context, cancel context.CancelFunc, parent *os.File, cmd *exec.Cmd, verify func(context.Context, string) bool) int {
	// Watch throughout signature verification. Also check for an already
	// closed pipe synchronously, without relying on goroutine scheduling.
	fd := int32(parent.Fd())
	probe := func() (int, error) {
		return unix.Poll([]unix.PollFd{{Fd: fd, Events: unix.POLLIN}}, 0)
	}
	if !parentAlive(ctx, probe) {
		return 1
	}
	go func() {
		var b [1]byte
		parent.Read(b[:])
		cancel()
	}()
	verifyCtx, done := context.WithTimeout(ctx, 6*time.Second)
	defer done()
	if !verify(verifyCtx, cmd.Path) || verifyCtx.Err() != nil || !parentAlive(ctx, probe) || cmd.Start() != nil {
		return 1
	}
	cmd.Wait()
	return cmd.ProcessState.ExitCode()
}

func tartPath(home string) string {
	return filepath.Join(home, ".local/share/mise/installs/tart", version, "tart.app/Contents/MacOS/tart")
}

func lockProbe(dir *os.Root) *os.File {
	f, err := dir.Open(".")
	if err != nil {
		return nil
	}
	if unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		f.Close()
		return nil
	}
	return f
}
