package mactest

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"golang.org/x/sys/unix"
)

const version = "2.43.0"
const requirement = `anchor apple generic and identifier "com.github.cirruslabs.tart" and certificate leaf[subject.OU] = "9M2P8L4D89" and certificate 1[field.1.2.840.113635.100.6.2.6] exists and certificate leaf[field.1.2.840.113635.100.6.1.13] exists and info[CFBundleShortVersionString] = "` + version + `" and info[CFBundleExecutable] = "tart"`

func verifyTart(ctx context.Context, bin string) bool {
	app := filepath.Dir(filepath.Dir(filepath.Dir(bin)))
	st, err := os.Lstat(bin)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0111 == 0 {
		return false
	}
	out, err := exec.CommandContext(ctx, "/usr/sbin/sysctl", "-n", "kern.hv_support").Output()
	if err != nil || strings.TrimSpace(string(out)) != "1" {
		return false
	}
	return exec.CommandContext(ctx, "/usr/bin/codesign", "--verify", "--strict", "-R="+requirement, app).Run() == nil
}

func (h *host) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, h.tart, args...)
	cmd.Dir = h.workspace
	cmd.Env = []string{"HOME=" + h.workspace, "PATH=/usr/bin:/bin:/usr/sbin:/sbin", "TART_HOME=" + h.workspace, "TART_NO_AUTO_PRUNE=1"}
	cmd.WaitDelay = 3 * time.Second
	return cmd
}

// Keep stdout bounded and separate from diagnostics. Neither belongs in
// the job log: even an approved guest can print sensitive data.
type output struct{ buf bytes.Buffer }

func (b *output) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > 2<<20 {
		return 0, io.ErrShortBuffer
	}
	return b.buf.Write(p)
}

func (h *host) call(ctx context.Context, args ...string) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := h.command(ctx, args...)
	var out output
	cmd.Stdout = &out
	err := cmd.Run()
	return strings.TrimSpace(out.buf.String()), err == nil
}

func (h *host) run(ctx context.Context, j *job.Job, base string) (r result, err error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	r = result{Passed: []string{}, DeveloperIDAssessment: "not_tested"}
	check := func(name string, probe func() bool) bool {
		j.Progress(name, nil)
		if ctx.Err() != nil || !probe() {
			r.Failed = name
			return false
		}
		r.Passed = append(r.Passed, name)
		return true
	}
	// A private TART_HOME also confines Tart's automatic temporary-file GC.
	// Never adopt another run's directory, even after a crash.
	if os.Mkdir(h.workspace, 0700) != nil {
		r.Failed = "reservation"
		return r, rpc.NewError(rpc.CodeUnavailable, "could not reserve private Tart workspace")
	}
	owned, statErr := os.Lstat(h.workspace)
	defer func() {
		j.Progress("cleanup", nil)
		current, e := os.Lstat(h.workspace)
		if statErr == nil && e == nil && current.IsDir() && os.SameFile(owned, current) && os.RemoveAll(h.workspace) == nil && absent(h.workspace) {
			r.Clean = true
		} else {
			err = rpc.NewError(rpc.CodeUnavailable, "could not verify cleanup. Inspect ~/.tart/atelier-validation locally")
		}
	}()
	if !check("clone", func() bool {
		if statErr != nil || !owned.IsDir() {
			return false
		}
		vms := filepath.Join(h.workspace, "vms")
		source := filepath.Join(vms, "source")
		if os.Mkdir(vms, 0700) != nil || os.Symlink(base, source) != nil {
			return false
		}
		_, ok := h.call(ctx, "clone", "source", "probe")
		return os.Remove(source) == nil && ok && absent(filepath.Join(vms, "probe", "state.vzvmsave"))
	}) {
		return r, rpc.NewError(rpc.CodeUnavailable, "could not clone the stopped local base")
	}

	if !check("configure_clone_display", func() bool {
		_, ok := h.call(ctx, "set", "probe", "--display", "1440x900px", "--no-display-refit")
		return ok
	}) {
		return r, rpc.NewError(rpc.CodeUnavailable, "could not configure the cloned display")
	}

	guest, stop := context.WithCancel(ctx)
	defer stop()
	var wait func() *int
	if !check("launch_tart", func() bool {
		wait = h.boot(guest, stop)
		return wait != nil
	}) {
		return r, rpc.NewError(rpc.CodeUnavailable, "could not launch isolated Tart")
	}
	defer func() {
		stop()
		r.TartExit = wait()
		if r.TartExit != nil && err == nil {
			r.Failed = "unexpected_exit"
			err = rpc.NewError(rpc.CodeUnavailable, "Tart exited before validation completed")
		}
	}()
	if !validateGuest(guest, h.call, check) {
		return r, rpc.Errorf(rpc.CodeUnavailable, "guest validation failed at %s", r.Failed)
	}
	return r, nil
}

// boot owns the only run handle. An early exit cancels guest probes.
// Wait reaps this exact process before cleanup, even on job cancellation.
func (h *host) boot(ctx context.Context, cancel context.CancelFunc) func() *int {
	syscall.ForkLock.RLock()
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM, 0)
	if err == nil {
		unix.CloseOnExec(pair[0])
		unix.CloseOnExec(pair[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil
	}
	guest := os.NewFile(uintptr(pair[0]), "guest")
	defer guest.Close()
	// Make the discard endpoint pollable so Close interrupts a blocked read.
	if unix.SetNonblock(pair[1], true) != nil {
		unix.Close(pair[1])
		return nil
	}
	sink := os.NewFile(uintptr(pair[1]), "discard")
	cmd := h.command(ctx, "run", "--net-fd=3", "--no-audio", "--no-clipboard", "--no-graphics", "probe")
	cmd.ExtraFiles = []*os.File{guest}
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	if cmd.Start() != nil {
		sink.Close()
		return nil
	}
	// Drain frames without forwarding or responding to any of them.
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		if _, err := io.Copy(io.Discard, sink); err != nil {
			cancel()
		}
	}()
	var exit *int
	done := make(chan struct{})
	go func() {
		defer close(done)
		cmd.Wait()
		if ctx.Err() == nil {
			exit = new(cmd.ProcessState.ExitCode())
		}
		cancel()
		sink.Close()
		<-drained
	}()
	return func() *int { <-done; return exit }
}
