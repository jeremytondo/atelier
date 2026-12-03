package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestServerRunShutsDownCleanly(t *testing.T) {
	sockets, err := os.MkdirTemp("", "at")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockets) })
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("ATELIER_SOCKET", filepath.Join(sockets, "server.sock"))
	t.Setenv("ATELIER_SERVE_SOCKET", "")

	// A context that's already done starts the server, then shuts it down.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var stdout, stderr strings.Builder
	if err := run(ctx, []string{"server", "run"}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("server run: %v\n%s", err, stderr.String())
	}
	for _, want := range []string{"server.sock", "serve.sock", "shutting down"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("log doesn't mention %q:\n%s", want, stderr.String())
		}
	}
	for _, name := range []string{"server.sock", "serve.sock"} {
		if _, err := os.Lstat(filepath.Join(sockets, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s remains after shutdown: %v", name, err)
		}
	}
}
