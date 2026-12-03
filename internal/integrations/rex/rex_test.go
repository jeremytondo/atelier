package rex_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/integrations/rex"
)

// fakeRex writes a rex that records its arguments, one per line, in a file
// next to it, then runs body.
func fakeRex(t *testing.T, body string) (path, argsFile string) {
	t.Helper()
	dir := t.TempDir()
	path = filepath.Join(dir, "rex")
	argsFile = filepath.Join(dir, "args")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + argsFile + "'\n" + body + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path, argsFile
}

func cli(path string) *rex.CLI {
	return &rex.CLI{Find: func() (string, error) { return path, nil }, Home: filepath.Dir(path)}
}

func TestCall(t *testing.T) {
	path, argsFile := fakeRex(t, `echo '{"revision":42}'`)
	var res struct{ Revision int }
	err := cli(path).Call(context.Background(), rex.MethodFocusBlock, rex.FocusBlockArgs{SessionID: "session:a", BlockID: "block:b"}, &res)
	if err != nil || res.Revision != 42 {
		t.Fatalf("Call = %+v, %v", res, err)
	}
	data, _ := os.ReadFile(argsFile)
	got := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	want := []string{"--autostart=false", "--color=never", "api", "call", "--", "session.focus_block", `{"session_id":"session:a","block_id":"block:b"}`}
	if !slices.Equal(got, want) {
		t.Errorf("rex ran with %q, want %q", got, want)
	}

	// No args sends an empty object.
	if err := cli(path).Call(context.Background(), rex.MethodServerVersion, nil, nil); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(argsFile)
	if !strings.HasSuffix(string(data), "server.version\n{}\n") {
		t.Errorf("rex ran with %q, want {} as args", data)
	}
}

func TestCallErrors(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		check      func(error) bool
	}{
		{"not running", `echo 'Error: no Rex server is running at /run/user/1000/rex/server.sock, and autostart is disabled' >&2; exit 4`,
			func(err error) bool { return errors.Is(err, rex.ErrNotRunning) }},
		{"server error", `echo 'Error: stream response "control-1" failed: session session:00 not found (status=404 code=session_not_found)' >&2; exit 3`,
			func(err error) bool {
				var e *rex.Error
				return errors.As(err, &e) && e.Code == "session_not_found" && e.Message == "session session:00 not found"
			}},
		{"server error before a log line", `echo 'Error: stream response "control-1" failed: block not found (status=404 code=not_found)' >&2; echo 'hint: run rex doctor' >&2; exit 3`,
			func(err error) bool {
				var e *rex.Error
				return errors.As(err, &e) && e.Code == "not_found" && e.Message == "block not found"
			}},
		{"other failure", `echo 'Error: something broke' >&2; echo 'Caused by: more' >&2; exit 1`,
			func(err error) bool { return err != nil && strings.HasSuffix(err.Error(), ": something broke") }},
		{"no Error line", `echo 'panic: oops' >&2; echo 'goroutine 1' >&2; exit 2`,
			func(err error) bool {
				return err != nil && strings.HasSuffix(err.Error(), ": panic: oops\ngoroutine 1")
			}},
		{"bad output", `echo 'not json'`,
			func(err error) bool { return err != nil && strings.Contains(err.Error(), "reading rex api call") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, _ := fakeRex(t, tc.body)
			var v rex.Version
			if err := cli(path).Call(context.Background(), rex.MethodServerVersion, nil, &v); !tc.check(err) {
				t.Errorf("Call = %v", err)
			}
		})
	}
}

func TestCallTimesOut(t *testing.T) {
	path, _ := fakeRex(t, `exec sleep 10`)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := cli(path).Call(ctx, rex.MethodServerVersion, nil, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Call past its deadline = %v, want a deadline error", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("Call took %s to give up", time.Since(start))
	}
}

// TestEnv runs rex in the user's home, without REX_SERVER, so it calls
// this machine's Rex.
func TestEnv(t *testing.T) {
	t.Setenv("REX_SERVER", "tcp://elsewhere:7297")
	t.Setenv("REX_TEST_KEPT", "1")
	path, _ := fakeRex(t, `printf '{"dir":"%s","server":"%s","kept":"%s"}' "$(pwd -P)" "${REX_SERVER-unset}" "${REX_TEST_KEPT-unset}"`)
	home := t.TempDir()
	c := &rex.CLI{Find: func() (string, error) { return path, nil }, Home: home}
	var got struct{ Dir, Server, Kept string }
	if err := c.Call(context.Background(), rex.MethodServerVersion, nil, &got); err != nil {
		t.Fatal(err)
	}
	want, _ := filepath.EvalSymlinks(home)
	if got.Dir != want || got.Server != "unset" || got.Kept != "1" {
		t.Errorf("rex ran in %q with REX_SERVER %q, REX_TEST_KEPT %q; want %q, unset, 1", got.Dir, got.Server, got.Kept, want)
	}
}

func TestNotInstalled(t *testing.T) {
	c := &rex.CLI{Find: func() (string, error) { return "", errors.New("not on PATH") }}
	if err := c.Call(context.Background(), rex.MethodServerVersion, nil, nil); !errors.Is(err, rex.ErrNotInstalled) {
		t.Errorf("Call without rex = %v, want ErrNotInstalled", err)
	}
	// rex removed since it was found.
	gone := filepath.Join(t.TempDir(), "rex")
	if err := cli(gone).Call(context.Background(), rex.MethodServerVersion, nil, nil); !errors.Is(err, rex.ErrNotInstalled) {
		t.Errorf("Call with rex removed = %v, want ErrNotInstalled", err)
	}
}

func TestFind(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	home := t.TempDir()
	if _, err := rex.Find(home); !errors.Is(err, rex.ErrNotInstalled) {
		t.Errorf("Find with no rex = %v, want ErrNotInstalled", err)
	}
	onPath := filepath.Join(bin, "rex")
	if err := os.WriteFile(onPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, err := rex.Find(home); got != onPath || err != nil {
		t.Errorf("Find = %q, %v, want PATH's %q as a last resort", got, err, onPath)
	}
	// An install location wins over PATH.
	shim := filepath.Join(home, ".local", "share", "mise", "shims", "rex")
	if err := os.MkdirAll(filepath.Dir(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shim, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, err := rex.Find(home); got != shim || err != nil {
		t.Errorf("Find = %q, %v, want mise's shim %q", got, err, shim)
	}
	local := filepath.Join(home, ".local", "bin", "rex")
	os.MkdirAll(filepath.Dir(local), 0o755)
	if err := os.WriteFile(local, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, err := rex.Find(home); got != local || err != nil {
		t.Errorf("Find = %q, %v, want %q first", got, err, local)
	}
}
