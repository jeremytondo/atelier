package macapp

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

func Local() Helper {
	self, err := os.Executable()
	if err != nil {
		return Helper{}
	}
	if real, err := filepath.EvalSymlinks(self); err == nil {
		self = real
	}
	dir := filepath.Dir(self)
	app := filepath.Dir(filepath.Dir(dir))
	if filepath.Ext(app) != ".app" || dir != filepath.Join(app, "Contents", "Helpers") {
		return Helper{}
	}
	path := filepath.Join(dir, "atelier-mac")
	v := &verifier{sign: systemCodesign}
	// Anchor before the bundle can be updated. Retry a failed check on use.
	_, _ = v.anchor(context.Background())
	return Helper{Path: path, Run: func(ctx context.Context, action string) ([]byte, error) {
		return verifiedOutput(ctx, []string{path, "support", action}, v.check)
	}}
}

func systemCodesign(ctx context.Context, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, "/usr/bin/codesign", args...).CombinedOutput()
}

// Match InstalledBuild.restart's suspended launch. The PID belongs to this
// child until Wait reaps it. No instruction runs between spawn and the
// dynamic signature check, even when a bundle swap races the path check.
func verifiedOutput(ctx context.Context, argv []string, check func(context.Context, string) error) ([]byte, error) {
	if err := check(ctx, argv[0]); err != nil {
		return nil, err
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	child, err := spawnSuspended(argv, w)
	w.Close()
	if err != nil {
		return nil, err
	}
	err = check(ctx, strconv.Itoa(child.Pid))
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		err = child.Signal(syscall.SIGCONT)
	}
	if err != nil {
		_ = child.Kill()
		_, _ = child.Wait()
		return nil, err
	}

	stop := context.AfterFunc(ctx, func() { _ = child.Kill() })
	defer stop()
	// Drain concurrently so a report larger than the pipe can complete.
	// Bound the drain if a descendant inherits the pipe after the helper exits.
	var data []byte
	var readErr error
	done := make(chan struct{})
	go func() {
		data, readErr = io.ReadAll(r)
		close(done)
	}()
	state, err := child.Wait()
	timer := time.AfterFunc(time.Second, func() { r.Close() })
	defer timer.Stop()
	<-done
	if err != nil {
		return nil, err
	}
	if !state.Success() {
		return nil, &exec.ExitError{ProcessState: state}
	}
	return data, readErr
}
