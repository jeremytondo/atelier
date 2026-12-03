package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jeremytondo/atelier/internal/testutil"
)

func TestServerRunShutsDownCleanly(t *testing.T) {
	sockets := testutil.SocketDir(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("ATELIER_SOCKET", filepath.Join(sockets, "server.sock"))
	t.Setenv("ATELIER_SERVE_SOCKET", "")

	// A context that's already done starts the server, then shuts it down.
	// The fleet would read the real Tailscale's status, so it's off.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var stdout, stderr strings.Builder
	if err := run(ctx, []string{"server", "run", "--fleet=false"}, strings.NewReader(""), &stdout, &stderr); err != nil {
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
