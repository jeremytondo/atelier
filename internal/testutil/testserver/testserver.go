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
	"github.com/jeremytondo/atelier/internal/version"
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
	FleetPolicyPath string
	// Configure registers test APIs before startup recovery.
	Configure func(*server.Server)
	// Dir is where the sockets and host_id go: a new temporary directory if
	// empty.
	Dir string
	// Hostname defaults to ws1.
	Hostname string
	// Build returns the server's build identity; it defaults to v0.4.0 with
	// no commit or dirty state.
	Build func() version.Info
	// OSImage returns the machine's Atelier OS image version, and whether
	// it runs one; it defaults to v0.2.1.
	OSImage func() (string, bool)
	// Tailscale reads Tailscale's state; it defaults to failing.
	Tailscale func(context.Context) (tailscale.Status, error)
	// TailnetAddrs simulates address changes on the loopback listener.
	TailnetAddrs func(context.Context) ([]netip.Addr, error)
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
	buildProbe := opts.Build
	if buildProbe == nil {
		buildProbe = func() version.Info { return version.Info{Version: "v0.4.0"} }
	}
	osImage := opts.OSImage
	if osImage == nil {
		osImage = func() (string, bool) { return "v0.2.1", true }
	}
	ts := &Server{Dir: dir, Socket: filepath.Join(dir, "server.sock")}
	s, err := server.New(server.Config{
		FleetPolicyPath: opts.FleetPolicyPath,
		SocketPath:      ts.Socket,
		TailnetPort:     "0",
		TailnetAddrs: func(ctx context.Context) ([]netip.Addr, error) {
			if opts.TailnetAddrs != nil {
				return opts.TailnetAddrs(ctx)
			}
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		},
		// Its callers come from 127.0.0.1 too, as if from other machines.
		LoopbackPeers: true,
		WhoIs:         whois,
		HostIDPath:    filepath.Join(dir, "host_id"),
		Probes: host.Probes{
			Hostname:  func() (string, error) { return hostname, nil },
			VM:        func(context.Context) bool { return false },
			OSImage:   osImage,
			Tailscale: tailscaleProbe,
			Build:     buildProbe,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if opts.Configure != nil {
		opts.Configure(s)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	ts.Server = s
	t.Cleanup(func() { ts.Stop(t) })
	ts.Tailnet = tailnetAddr(t, s)
	return ts
}

// tailnetAddr is where Start bound the tailnet listener.
func tailnetAddr(t testing.TB, s *server.Server) string {
	t.Helper()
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
	t.Fatal("the tailnet listener isn't bound")
	return ""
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
