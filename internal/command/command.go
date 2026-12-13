// Package command runs the external programs Atelier drives, such as mise, gh
// and sudo. A program either shares the user's streams, so its own output and
// prompts reach them, or runs for what it prints. Either way, a failure names
// the program, and carries its stderr when that was captured.
package command

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Runner runs programs: Run those that change something, showing their
// progress, and Output those run for what they print. Callers such as the
// server's job-backed methods supply one, and tests replace it.
type Runner interface {
	// Run runs a program that changes something, showing its progress.
	Run(ctx context.Context, name string, args ...string) error
	// Output runs a program and returns what it prints, trimmed.
	Output(ctx context.Context, name string, args ...string) (string, error)
}

// Streams are what a program shares with the user.
type Streams struct {
	// Stdin is nil, which reads as /dev/null, when nothing may be read from
	// the user: with a token on standard input, nothing else may read it.
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	// Env is added to the environment the program inherits.
	Env []string
	// Dir is the directory the program runs in; empty means this
	// process's.
	Dir string
}

// waitDelay is how long a program ctx killed has to close its output, so a
// child it left holding it can't keep Run or Output waiting.
const waitDelay = time.Second

// Run runs a program on the streams. When ctx ends it first, its error
// wraps ctx's, so a deadline reads as a timeout.
func (s Streams) Run(ctx context.Context, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = s.Stdin, s.Stdout, s.Stderr
	cmd.Dir = s.Dir
	cmd.WaitDelay = waitDelay
	if len(s.Env) > 0 {
		cmd.Env = append(cmd.Environ(), s.Env...)
	}
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("%s: %w", describe(name, args), ctx.Err())
		}
		return fmt.Errorf("%s: %w", describe(name, args), err)
	}
	return nil
}

// WithStdin returns the streams with stdin replaced.
func (s Streams) WithStdin(stdin io.Reader) Streams {
	s.Stdin = stdin
	return s
}

// Output runs a program with no input and returns what it prints, trimmed.
// When ctx ends it first, its error wraps ctx's, as Run's does.
func Output(ctx context.Context, name string, args ...string) (string, error) {
	return OutputIn(ctx, "", name, args...)
}

// OutputIn is Output, run in dir, or in this process's directory when dir
// is empty.
func OutputIn(ctx context.Context, dir, name string, args ...string) (string, error) {
	return Streams{Dir: dir}.Capture(ctx, name, args...)
}

// Capture returns trimmed stdout while leaving stdin and stderr available
// for an interactive prompt. Include diagnostics in errors as Output does.
func (s Streams) Capture(ctx context.Context, name string, args ...string) (string, error) {
	var stdout, stderr bytes.Buffer
	s.Stdout = &stdout
	if s.Stderr != nil {
		s.Stderr = io.MultiWriter(s.Stderr, &stderr)
	} else {
		s.Stderr = &stderr
	}
	if err := s.Run(ctx, name, args...); err != nil {
		if detail := strings.TrimSpace(stderr.String()); detail != "" && ctx.Err() == nil {
			return "", fmt.Errorf("%s: %s", describe(name, args), detail)
		}
		return "", err
	}
	return strings.TrimSpace(stdout.String()), nil
}

func describe(name string, args []string) string {
	return strings.Join(append([]string{filepath.Base(name)}, args...), " ")
}
