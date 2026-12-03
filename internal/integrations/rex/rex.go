// Package rex drives Rex, the terminal multiplexer, through its control API:
// `rex api call METHOD ARGS` sends one request to the Rex server and prints
// the method's JSON result. It's Rex's documented interface for scripts, and
// `rex api describe METHOD` documents each method's schemas.
//
// A call never starts a Rex server (--autostart=false), and ignores
// REX_SERVER: Atelier only looks at the Rex the user runs on this machine.
package rex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// exitNotRunning is rex's exit code when no server answers and autostart is
// off.
const exitNotRunning = 4

var (
	// ErrNotInstalled is returned when rex can't be found.
	ErrNotInstalled = errors.New("rex isn't installed")
	// ErrNotRunning is returned when no Rex server is running.
	ErrNotRunning = errors.New("no Rex server is running")
)

// Error is an error the Rex server returned for a request, with its code,
// such as not_found, session_not_found or bad_request.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return fmt.Sprintf("rex: %s (%s)", e.Message, e.Code) }

// Find returns rex from where it's installed for the user, ~/.local/bin or
// else mise's shims, and only then from PATH: a fixed install location
// can't be shadowed by whatever directory comes first on the server's PATH,
// which a service's PATH usually lacks anyway.
func Find(home string) (string, error) {
	if home != "" {
		for _, dir := range []string{
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, ".local", "share", "mise", "shims"),
		} {
			path := filepath.Join(dir, "rex")
			if info, err := os.Stat(path); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
				return path, nil
			}
		}
	}
	if path, err := exec.LookPath("rex"); err == nil {
		return path, nil
	}
	return "", ErrNotInstalled
}

// CLI calls Rex's control API by running rex. It's safe for concurrent use.
type CLI struct {
	// Find returns rex's path, or an error when there's none; it defaults
	// to Find in Home. It's called for every call, so rex installed while
	// the server runs is found.
	Find func() (string, error)
	// Home is the user's home directory, where rex runs, so mise's shims
	// read the user's global config; it defaults to os.UserHomeDir.
	Home string
}

// home is the user's home directory, or "" when there's no usable one.
func (c *CLI) home() string {
	home := c.Home
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if info, err := os.Stat(home); err != nil || !info.IsDir() || !filepath.IsAbs(home) {
		return ""
	}
	return home
}

// rex returns rex's path.
func (c *CLI) rex(home string) (string, error) {
	find := c.Find
	if find == nil {
		find = func() (string, error) { return Find(home) }
	}
	path, err := find()
	if err != nil && !errors.Is(err, ErrNotInstalled) {
		return "", fmt.Errorf("%w: %v", ErrNotInstalled, err)
	}
	return path, err
}

// env is the environment rex runs in: the server's, without REX_SERVER,
// so rex calls this machine's Rex server.
func env() []string {
	return slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "REX_SERVER=") })
}

// Call calls a method of Rex's control API with args, which marshal to a
// JSON object, and decodes its result into result. It fails with
// ErrNotInstalled, ErrNotRunning, an *Error from the server, or ctx's
// error when ctx ends first.
func (c *CLI) Call(ctx context.Context, method string, args, result any) error {
	home := c.home()
	path, err := c.rex(home)
	if err != nil {
		return err
	}
	if args == nil {
		args = struct{}{}
	}
	body, err := json.Marshal(args)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, path, "--autostart=false", "--color=never", "api", "call", "--", method, string(body))
	cmd.Env, cmd.Dir = env(), home
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		switch {
		case ctx.Err() != nil:
			return fmt.Errorf("rex api call %s: %w", method, ctx.Err())
		case errors.Is(err, os.ErrNotExist), errors.Is(err, exec.ErrNotFound):
			// Removed since it was found.
			return fmt.Errorf("%w: %v", ErrNotInstalled, err)
		}
		return callError(method, err, stderr.String())
	}
	if result == nil {
		return nil
	}
	if err := json.Unmarshal(stdout.Bytes(), result); err != nil {
		return fmt.Errorf("reading rex api call %s: %w", method, err)
	}
	return nil
}

// serverError matches rex's message for an error the server returned, as
// in `Error: stream response "control-1" failed: session session:<uuid>
// not found (status=404 code=session_not_found)`.
var serverError = regexp.MustCompile(`^(?:Error: )?(?:stream response "[^"]*" failed: )?(.*?) \(status=\d+ code=([a-z_]+)\)$`)

// callError is the error rex ended with, from its exit code and stderr: a
// server's error, else its first `Error:` line, else all it printed.
func callError(method string, err error, stderr string) error {
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == exitNotRunning {
		return ErrNotRunning
	}
	msg := strings.TrimSpace(stderr)
	lines := strings.Split(msg, "\n")
	for _, line := range lines {
		if m := serverError.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			return &Error{Code: m[2], Message: m[1]}
		}
	}
	for _, line := range lines {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "Error: "); ok {
			msg = rest
			break
		}
	}
	if msg == "" {
		return fmt.Errorf("rex api call %s: %w", method, err)
	}
	return fmt.Errorf("rex api call %s: %s", method, msg)
}
