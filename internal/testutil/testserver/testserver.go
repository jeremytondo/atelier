// Package testserver runs an in-process Atelier server for tests of its
// clients. Only tests import it.
package testserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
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
	// Dir holds the server's socket and host_id. Another server started in
	// it is the same machine, restarted.
	Dir string
	// Socket is server.sock's path.
	Socket string
	// Tailnet is the tailnet listener's address, host:port. It listens on
	// 127.0.0.1, as if that were the machine's tailnet address.
	Tailnet string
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
	// WhoIs says who each connection to the tailnet listener comes from;
	// it defaults to failing.
	WhoIs func(context.Context, netip.Addr) (tailscale.WhoIs, error)
}

// Start runs a server on a temporary socket, and its tailnet listener on
// 127.0.0.1, with fake probes: host ws1, OS image v0.2.1, Atelier v0.4.0,
// and Tailscale unreadable. It shuts down when the test ends.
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
	whois := opts.WhoIs
	if whois == nil {
		whois = func(context.Context, netip.Addr) (tailscale.WhoIs, error) {
			return tailscale.WhoIs{}, errors.New("no tailscale here")
		}
	}
	ts := &Server{Dir: dir, Socket: filepath.Join(dir, "server.sock")}
	s, err := server.New(server.Config{
		SocketPath:  ts.Socket,
		TailnetPort: "0",
		TailnetAddrs: func(context.Context) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		},
		WhoIs:      whois,
		HostIDPath: filepath.Join(dir, "host_id"),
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
	ts.Tailnet = waitTailnet(t, s)
	return ts
}

// waitTailnet waits for the tailnet listener to be bound, and returns its
// address.
func waitTailnet(t testing.TB, s *server.Server) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		raw, err := s.Registry().Call(context.Background(), "server.status", nil)
		if err != nil {
			t.Fatal(err)
		}
		var st server.Status
		if err := json.Unmarshal(raw, &st); err != nil {
			t.Fatal(err)
		}
		for _, l := range st.Listeners {
			if l.Admission == server.TailscaleOwner && len(l.Addresses) > 0 {
				return l.Addresses[0]
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the tailnet listener wasn't bound")
		}
		time.Sleep(5 * time.Millisecond)
	}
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
