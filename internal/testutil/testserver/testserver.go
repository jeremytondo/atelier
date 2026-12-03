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
	// Dir holds the server's sockets and host_id. Another server started in
	// it is the same machine, restarted.
	Dir string
	// Socket and Serve are server.sock's and serve.sock's paths.
	Socket, Serve string
}

// Options adjust a test server. The zero value is Start's.
type Options struct {
	// Dir is where the sockets and host_id go: a new temporary directory if
	// empty.
	Dir string
	// Hostname defaults to ws1.
	Hostname string
	// Tailscale reads Tailscale's state; it defaults to failing.
	Tailscale func(context.Context) (tailscale.Status, error)
}

// Start runs a server on temporary sockets with fake probes: host ws1, OS
// image v0.2.1, Atelier v0.4.0, and Tailscale unreadable. It shuts down when
// the test ends.
func Start(t testing.TB) *Server {
	t.Helper()
	return StartWith(t, Options{})
}

// StartWith runs a server as Start does, adjusted by opts.
func StartWith(t testing.TB, opts Options) *Server {
	t.Helper()
	dir := opts.Dir
	if dir == "" {
		dir = testutil.SocketDir(t)
	}
	hostname := opts.Hostname
	if hostname == "" {
		hostname = "ws1"
	}
	tailscaleProbe := opts.Tailscale
	if tailscaleProbe == nil {
		tailscaleProbe = func(context.Context) (tailscale.Status, error) {
			return tailscale.Status{}, errors.New("no tailscale here")
		}
	}
	ts := &Server{Dir: dir, Socket: filepath.Join(dir, "server.sock"), Serve: filepath.Join(dir, "serve.sock")}
	s, err := server.New(server.Config{
		SocketPath:      ts.Socket,
		ServeSocketPath: ts.Serve,
		HostIDPath:      filepath.Join(dir, "host_id"),
		Probes: host.Probes{
			Hostname:  func() (string, error) { return hostname, nil },
			VM:        func(context.Context) bool { return false },
			OSImage:   func() (string, bool) { return "v0.2.1", true },
			Tailscale: tailscaleProbe,
			Version:   func() string { return "v0.4.0" },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	ts.Server = s
	t.Cleanup(func() { ts.Stop(t) })
	return ts
}

// Stop shuts the server down. Stopping it again does nothing.
func (s *Server) Stop(t testing.TB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Errorf("Shutdown: %v", err)
	}
}
