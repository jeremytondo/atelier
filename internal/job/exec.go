package job

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jeremytondo/atelier/internal/command"
)

// Runner is a command.Runner that runs programs in Job: Run as Exec does, so
// their output streams as Job's log lines, and Output as command.Output does,
// so Job may be nil when only reading.
type Runner struct {
	Job *Job
	// Env is added to the inherited environment for both reads and writes.
	Env []string
}

func (r Runner) Run(ctx context.Context, name string, args ...string) error {
	return r.Job.exec(ctx, r.Env, name, args...)
}

func (r Runner) Output(ctx context.Context, name string, args ...string) (string, error) {
	return command.Streams{Env: r.Env}.Capture(ctx, name, args...)
}

// execGrace is how long a program has to exit after SIGTERM, and its
// children to let go of its output, once the job is canceled.
const execGrace = 5 * time.Second

// Exec runs a program directly, in its own process group, with no terminal
// and no input, and logs each line it writes to stdout and stderr as it's
// written. It first logs the command line as an info line. When ctx is done
// the program's whole process group gets SIGTERM, then SIGKILL if the
// program hasn't finished within a few seconds; a program the server may not
// signal, such as one sudo runs as root, is left to finish, and Exec waits
// for it. A program that fails returns an error naming it, with its exit
// status and the last line it wrote to stderr.
func (o *Job) Exec(ctx context.Context, name string, args ...string) error {
	return o.exec(ctx, nil, name, args...)
}

func (o *Job) exec(ctx context.Context, env []string, name string, args ...string) error {
	cmdline := strings.Join(append([]string{filepath.Base(name)}, args...), " ")
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w", cmdline, err)
	}
	o.Log(Info, "$ "+cmdline)
	cmd := exec.Command(name, args...)
	if len(env) > 0 {
		cmd.Env = append(cmd.Environ(), env...)
	}
	stdout := &lineWriter{o: o, stream: Stdout}
	stderr := &lineWriter{o: o, stream: Stderr}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// A child that outlives the program, holding its output, can't hold up
	// Wait for longer than this.
	cmd.WaitDelay = execGrace
	err := o.runGroup(ctx, cmd)
	stdout.Close()
	stderr.Close()
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return fmt.Errorf("%s: %w", cmdline, ctx.Err())
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && stderr.last != "" {
		return fmt.Errorf("%s: %v: %s", cmdline, err, stderr.last)
	}
	return fmt.Errorf("%s: %w", cmdline, err)
}

// runGroup runs cmd, which leads its own process group. Once ctx is done
// the group gets SIGTERM, then SIGKILL after execGrace, unless it may not be
// signaled, which is logged. Nothing is signaled once Wait has returned,
// when the group's ID may name another one.
func (o *Job) runGroup(ctx context.Context, cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	var mu sync.Mutex
	waited := false
	// signal reports false once there's nothing left to signal.
	signal := func(sig syscall.Signal) bool {
		mu.Lock()
		defer mu.Unlock()
		if waited {
			return false
		}
		switch err := syscall.Kill(-cmd.Process.Pid, sig); {
		case errors.Is(err, syscall.EPERM):
			o.Logf("Can't stop %s, which runs as another user; waiting for it to finish.", filepath.Base(cmd.Path))
			return false
		case errors.Is(err, syscall.ESRCH):
			return false
		}
		return true
	}
	stop := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
		case <-stop:
			return
		}
		if !signal(syscall.SIGTERM) {
			return
		}
		timer := time.NewTimer(execGrace)
		defer timer.Stop()
		select {
		case <-timer.C:
			signal(syscall.SIGKILL)
		case <-stop:
		}
	}()
	err := cmd.Wait()
	mu.Lock()
	waited = true
	mu.Unlock()
	close(stop)
	return err
}

// lineWriter logs what's written to it a line at a time. A line longer
// than maxLine is cut, rather than held whole.
type lineWriter struct {
	o      *Job
	stream Stream
	buf    []byte
	// last is the last non-blank line.
	last string
}

func (w *lineWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		chunk := p
		if i >= 0 {
			chunk = p[:i]
		}
		// Keep one byte past maxLine, so Log knows to mark the cut.
		if room := maxLine + 1 - len(w.buf); room > 0 {
			w.buf = append(w.buf, chunk[:min(room, len(chunk))]...)
		}
		if i < 0 {
			break
		}
		w.emit()
		p = p[i+1:]
	}
	return n, nil
}

// Close logs a last line that didn't end in a newline.
func (w *lineWriter) Close() error {
	if len(w.buf) > 0 {
		w.emit()
	}
	return nil
}

func (w *lineWriter) emit() {
	line := strings.TrimSuffix(string(w.buf), "\r")
	w.buf = w.buf[:0]
	if strings.TrimSpace(line) != "" {
		w.last = line
	}
	w.o.Log(w.stream, line)
}
