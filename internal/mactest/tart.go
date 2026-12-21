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

func (w *workspace) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, w.tart, args...)
	cmd.Dir = w.dir.Name()
	cmd.Env = tartEnv(cmd.Dir)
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

func (w *workspace) call(ctx context.Context, args ...string) (string, bool) {
	out, code := w.execute(ctx, nil, args...)
	return strings.TrimSpace(out), code == 0
}

// Tart exec passes through the guest exit code. A transport failure or
// a lost workspace binding cannot establish a successful assessment.
func (w *workspace) execute(ctx context.Context, stdin []byte, args ...string) (string, int) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := w.command(ctx, args...)
	var out, diagnostic output
	cmd.Stdout = &out
	ps := len(args) > 2 && args[0] == "exec" && args[2] == "/bin/ps"
	if ps || len(args) > 2 && args[0] == "exec" && args[2] == "/usr/bin/stat" {
		cmd.Stderr = &diagnostic
	}
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	if !w.owned() {
		return "", -1
	}
	err := cmd.Run()
	if !w.owned() || ctx.Err() != nil {
		return "", -1
	}
	if exit, ok := err.(*exec.ExitError); ok {
		// A missing PID requires empty stdout and stderr. A tool or
		// transport diagnostic cannot confirm process exit.
		if ps && diagnostic.buf.Len() != 0 {
			return "", -1
		}
		// Peekaboo writes JSON receipts to stdout even on failed dispatch.
		if cmd.Stderr == nil || ps {
			return out.buf.String(), exit.ExitCode()
		}
		return diagnostic.buf.String(), exit.ExitCode()
	}
	if err != nil {
		return "", -1
	}
	return out.buf.String(), 0
}

func (h *host) run(ctx context.Context, j *job.Job, base *vmFiles, pin *artifact) (r result, err error) {
	r = result{Passed: []string{}, DeveloperIDAssessment: "not_tested"}
	check := r.check(j, ctx)
	var data []byte
	if pin != nil && !check("artifact_sha256", func() bool {
		data = pin.read(h.home)
		return data != nil
	}) {
		r.Clean = true // No workspace or VM has been created.
		return r, rpc.NewError(rpc.CodeRefused, "check the owner, size and SHA-256 of the regular, single-link ZIP in ~/atelier-mac-test/apps")
	}
	return h.validateClone(ctx, j, base, pin, data, r, nil)
}

func (r *result) check(j *job.Job, ctx context.Context) func(string, func() bool) bool {
	return func(name string, probe func() bool) bool {
		j.Progress(name, nil)
		if ctx.Err() != nil || !probe() {
			r.Failed = name
			// Later evidence export and teardown can cross the deadline.
			if r.Session != nil {
				r.Session.Expired = ctx.Err() == context.DeadlineExceeded
			}
			return false
		}
		r.Passed = append(r.Passed, name)
		return true
	}
}

func (r result) reservationFailure(path string) (result, error) {
	r.Clean = false
	r.Failed = "reservation"
	r.CleanupError = "Could not reserve a private workspace. Check job.list and inspect ~/.tart/" + filepath.Base(path) + " locally. Preserve files of uncertain ownership"
	return r, rpc.NewError(rpc.CodeUnavailable, r.CleanupError)
}

func (h *host) validateClone(ctx context.Context, j *job.Job, base *vmFiles, pin *artifact, data []byte, initial result, plan *plan) (r result, err error) {
	limit := 4 * time.Minute
	if plan != nil && plan.attend != nil {
		limit = attendedLimit
	} else if plan != nil {
		limit = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	r = initial
	r.Clean = false
	check := r.check(j, ctx)
	// A private TART_HOME also confines Tart's automatic temporary-file GC.
	// Never adopt another run's directory, even after a crash.
	if os.Mkdir(h.workspace, 0700) != nil {
		return r.reservationFailure(h.workspace)
	}
	dir, openErr := os.OpenRoot(h.workspace)
	if openErr != nil {
		return r.reservationFailure(h.workspace)
	}
	w := &workspace{host: h, dir: dir, base: base, cancel: cancel}
	defer func() {
		j.Progress("cleanup", nil)
		r.Clean = w.cleanup()
		if home := w.consoleHome; home != nil {
			// Only the signed helper's private runtime directories can be
			// discarded. Never follow a replacement home or other entries.
			if !sameDir(home) || home.RemoveAll("Library") != nil || home.RemoveAll("tmp") != nil || !sameDir(home) || os.Remove(home.Name()) != nil {
				r.Clean = false
			}
			home.Close()
		}
		if !r.Clean {
			r.CleanupError = "could not verify cleanup. Inspect ~/.tart/atelier-validation and any ~/.tart/atelier-console-* for moved or replaced entries. Do not remove unrelated files"
			err = rpc.NewError(rpc.CodeUnavailable, r.CleanupError)
		}
	}()
	if !check("clone", func() bool {
		if !sameDir(dir) || dir.Mkdir("vms", 0700) != nil {
			return false
		}
		vms, err := dir.OpenRoot("vms")
		if err != nil {
			return false
		}
		w.vms = vms
		return w.clone(ctx)
	}) {
		return r, rpc.NewError(rpc.CodeUnavailable, "could not clone the stopped local base. Check APFS clone support and available space")
	}

	if plan != nil {
		w.supervised = h.guard
		w.attended = plan.attend != nil
		if w.attended {
			w.viewer = plan.attend.viewer
			if w.viewer != nil {
				w.jump = w.viewer.jump != nil
				w.supervised = true
			}
		}
		if !w.record(j, &r) {
			r.Failed = "checkpoint"
			return r, rpc.NewError(rpc.CodeUnavailable, "could not record clone ownership")
		}
	}
	if !check("configure_clone_display", func() bool {
		_, ok := w.call(ctx, "set", "probe", "--display", "1440x900px", "--no-display-refit", "--random-mac")
		return ok
	}) {
		return r, rpc.NewError(rpc.CodeUnavailable, "could not configure the cloned display")
	}

	guest, stop := context.WithCancel(ctx)
	defer stop()
	var wait func() *int
	if !check("launch_tart", func() bool {
		wait = w.boot(guest, stop, plan != nil && r.Network == standard)
		return wait != nil
	}) {
		return r, rpc.NewError(rpc.CodeUnavailable, "could not launch isolated Tart")
	}
	defer func() {
		if w.attended && err == nil {
			r.TartExit = wait()
			if ctx.Err() != nil || r.TartExit == nil || *r.TartExit != 0 || !w.owned() || !plan.attend.retain(ctx, w.probe) {
				r.Failed = "shutdown_or_snapshot"
				err = rpc.NewError(rpc.CodeUnavailable, "clean guest shutdown or snapshot unconfirmed. Inspect cleanup before retrying")
			}
			return
		}
		stop()
		r.TartExit = wait()
		if r.TartExit != nil && (err == nil || err == context.Canceled) {
			r.Failed = "unexpected_exit"
			err = rpc.NewError(rpc.CodeUnavailable, "Tart exited before validation completed")
		}
	}()
	if plan != nil && plan.evidence != nil {
		defer func() {
			if !plan.export(w, &r, j.ID()) && err == nil {
				r.Failed = "export_evidence"
				r.Session.Expired = ctx.Err() == context.DeadlineExceeded
				err = rpc.NewError(rpc.CodeUnavailable, "could not capture or save guest evidence")
			}
		}()
	}
	w.verifySharingOff = plan != nil && plan.verifySharingOff
	if !w.validateGuest(guest, check) || pin != nil && !w.assess(guest, pin, data, check, &r) {
		return r, guestFailure(r.Failed)
	}
	if plan != nil {
		if w.attended {
			if !plan.attend.present(guest, w, pin, check) {
				return r, guestFailure(r.Failed)
			}
			return r, nil
		}
		// A detached verification has no evidence destination. Fail closed
		// on an incomplete plan before launching the app.
		if (plan.evidence == nil || plan.verifyRemoval != nil) && !check("preparation_removed", func() bool {
			path := plan.verifyRemoval
			return plan.evidence == nil && path != nil && *path != "" && w.missing(guest, *path)
		}) {
			return r, guestFailure(r.Failed)
		}
		if !plan.launch(guest, w, &r, check) {
			return r, guestFailure(r.Failed)
		}
		if plan.verifyRemoval != nil {
			return r, nil
		}
		err = plan.interact(guest, w, &r, j)
		r.Session.Expired = err != nil && ctx.Err() == context.DeadlineExceeded
		if r.Session.Expired && (r.Failed == "" || r.Failed == "guest_transport") {
			r.Failed = "session_expired"
		} else if err == context.Canceled && ctx.Err() == nil {
			r.Failed = "guest_transport"
			err = rpc.NewError(rpc.CodeUnavailable, "guest session interrupted. Do not replay input")
		}
		return r, err
	}
	return r, nil
}

func discardNetwork() (*os.File, *os.File) {
	syscall.ForkLock.RLock()
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM, 0)
	if err == nil {
		unix.CloseOnExec(pair[0])
		unix.CloseOnExec(pair[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, nil
	}
	guest := os.NewFile(uintptr(pair[0]), "guest")

	// Make the discard endpoint pollable so Close interrupts a blocked read.
	if unix.SetNonblock(pair[1], true) != nil {
		guest.Close()
		unix.Close(pair[1])
		return nil, nil
	}
	sink := os.NewFile(uintptr(pair[1]), "discard")
	return guest, sink
}

// boot owns the only run handle. An early exit cancels guest probes.
// Wait reaps this exact process before cleanup, even on job cancellation.
func (w *workspace) boot(ctx context.Context, cancel context.CancelFunc, connected bool) func() *int {
	if w.jump && (connected || !w.attended || !w.supervised || w.viewer == nil) {
		return nil
	}
	mode := offline
	switch {
	case connected:
		mode = standard
	case w.jump:
		mode = jumpMode
	case w.attended:
		mode = attendedMode
	}
	cmd := tartRun(ctx, w.tart, w.dir.Name(), mode)
	var sink *os.File
	if !connected {
		guest, discard := discardNetwork()
		if guest == nil {
			return nil
		}
		defer guest.Close()
		sink = discard
		cmd.ExtraFiles = []*os.File{guest}
	}
	closeSink := func() {
		if sink != nil {
			sink.Close()
		}
	}
	var parent *os.File
	if w.viewer != nil && !w.jump {
		if connected || !w.attended || !w.supervised || !w.owned() {
			closeSink()
			return nil
		}
		helper := w.helper(ctx, w.viewer.policy.Console)
		if helper == "" {
			closeSink()
			return nil
		}
		lock := lockProbe(w.probe.dir)
		if lock == nil {
			closeSink()
			return nil
		}
		defer lock.Close()
		files := append(cmd.ExtraFiles, lock)
		cmd = exec.CommandContext(ctx, helper)
		cmd.Dir = w.dir.Name()
		// Keep AppKit preferences and framework caches out of the
		// strictly checked workspace and the logged-in owner's home.
		home, err := os.MkdirTemp(filepath.Dir(cmd.Dir), "atelier-console-")
		if err != nil {
			closeSink()
			return nil
		}
		w.consoleHome, err = os.OpenRoot(home)
		if err != nil || !sameDir(w.consoleHome) || w.consoleHome.Mkdir("tmp", 0700) != nil {
			closeSink()
			return nil
		}
		cmd.Env = []string{systemPath, "HOME=" + home, "CFFIXED_USER_HOME=" + home, "TMPDIR=" + filepath.Join(home, "tmp"), "TART_HOME=" + cmd.Dir}
		cmd.ExtraFiles = files
		cmd.WaitDelay = 5 * time.Second
		writer := w.viewer.attach(cmd)
		if writer == nil {
			closeSink()
			return nil
		}
		defer writer.Close()
	} else if w.supervised {
		bin, e := os.Executable()
		if e != nil {
			closeSink()
			return nil
		}
		lock := lockProbe(w.probe.dir)
		if lock == nil {
			closeSink()
			return nil
		}
		defer lock.Close()
		reader, writer, pipeErr := os.Pipe()
		if pipeErr != nil {
			closeSink()
			return nil
		}
		defer reader.Close()
		parent = writer
		files := append(cmd.ExtraFiles, lock)
		cmd = exec.CommandContext(ctx, bin, GuardArg)
		cmd.Dir = w.dir.Name()
		cmd.Env = append(tartEnv(cmd.Dir), guardNetwork+"="+string(mode))
		cmd.Stdin = reader
		cmd.ExtraFiles = files
		cmd.WaitDelay = 7 * time.Second
	}
	var atStop, vsockAtStop os.FileInfo
	cmd.Cancel = func() error {
		var err error
		atStop, vsockAtStop, err = w.interruptGuest(cmd.Process)
		return err
	}
	if !w.owned() || cmd.Start() != nil {
		if parent != nil {
			parent.Close()
		}
		closeSink()
		return nil
	}
	w.runCtx = ctx
	// Drain frames without forwarding or responding to any of them.
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		if sink == nil {
			return
		}
		if _, err := io.Copy(io.Discard, sink); err != nil {
			cancel()
		}
	}()
	var exit *int
	done := make(chan struct{})
	go func() {
		defer close(done)
		cmd.Wait()
		if parent != nil {
			parent.Close()
		}
		if ctx.Err() == nil {
			exit = new(cmd.ProcessState.ExitCode())
		}
		cancel()
		closeSink()
		<-drained
	}()
	return func() *int {
		<-done
		// Wait has joined Cancel. Only the job goroutine updates bindings.
		w.runCtx = nil
		if w.supervised {
			if lock := lockProbe(w.probe.dir); lock == nil {
				w.lost = true
			} else {
				lock.Close()
			}
		}
		if vsockAtStop != nil {
			if w.vsock == nil {
				w.vsock = vsockAtStop
			} else if !os.SameFile(w.vsock, vsockAtStop) {
				w.lost = true
			}
		}
		if w.socket == nil {
			w.socket = atStop
		} else if atStop != nil && !os.SameFile(w.socket, atStop) {
			w.lost = true
		}
		return exit
	}
}

// Tart can bind between guest probes. A first observation before a
// failed interrupt cannot prove that either socket belongs to this run.
func (w *workspace) interruptGuest(process *os.Process) (os.FileInfo, os.FileInfo, error) {
	observe := func(name string) os.FileInfo {
		info, err := w.probe.dir.Lstat(name)
		if err != nil || info.Mode()&os.ModeSocket == 0 || !singleLink(info) {
			return nil
		}
		return info
	}
	control := observe("control.sock")
	var vsock os.FileInfo
	if w.jump {
		vsock = observe(jumpSocket)
	}
	if err := process.Signal(os.Interrupt); err != nil {
		return nil, nil, err
	}
	return control, vsock, nil
}
