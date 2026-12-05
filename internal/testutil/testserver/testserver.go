// Package testserver runs an in-process Atelier server for tests of its
// clients. Only tests import it.
package testserver

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/host"
	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/testutil"
)

// Server is a running test server.
type Server struct {
	*server.Server
	// Socket and Serve are server.sock's and serve.sock's paths.
	Socket, Serve string
}

// Start runs a server on temporary sockets with fake probes: host ws1, OS
// image v0.2.1, Atelier v0.4.0, and Tailscale unreadable. It shuts down when
// the test ends.
func Start(t testing.TB) *Server {
	t.Helper()
	dir := testutil.SocketDir(t)
	ts := &Server{Socket: filepath.Join(dir, "server.sock"), Serve: filepath.Join(dir, "serve.sock")}
	s, err := server.New(server.Config{
		SocketPath:      ts.Socket,
		ServeSocketPath: ts.Serve,
		HostIDPath:      filepath.Join(dir, "host_id"),
		Probes: host.Probes{
			Hostname: func() (string, error) { return "ws1", nil },
			VM:       func(context.Context) bool { return false },
			OSImage:  func() (string, bool) { return "v0.2.1", true },
			Tailscale: func(context.Context) (tailscale.Status, error) {
				return tailscale.Status{}, errors.New("no tailscale here")
			},
			Version: func() string { return "v0.4.0" },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	})
	ts.Server = s
	return ts
}
