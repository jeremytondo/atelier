package server

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jeremytondo/atelier/internal/host"
)

// tailnetWatch is how often the server looks at the machine's tailnet
// addresses, to bind the tailnet listener once Tailscale comes up and to
// follow its addresses when they change.
var tailnetWatch = 10 * time.Second

// tailnetListener is the tailnet listener's sockets: one per tailnet
// address, bound on the same port. mu guards them.
type tailnetListener struct {
	mu    sync.Mutex
	bound map[netip.Addr]net.Listener
	// problem says why the listener isn't bound at every tailnet address,
	// or is empty when it is.
	problem string
}

// tailnetState is the tailnet listener's bound addresses, as host:port, and
// why it isn't bound at every tailnet address, if it isn't.
func (s *Server) tailnetState() ([]string, string) {
	t := &s.tailnet
	t.mu.Lock()
	defer t.mu.Unlock()
	addrs := make([]string, 0, len(t.bound))
	for _, ln := range t.bound {
		addrs = append(addrs, ln.Addr().String())
	}
	slices.Sort(addrs)
	return addrs, t.problem
}

// watchTailnet binds the tailnet listener at the machine's tailnet
// addresses, now and every tailnetWatch, serving them with hs, until ctx is
// done. It returns once what it served has stopped, which hs.Shutdown
// does.
func (s *Server) watchTailnet(ctx context.Context, l Listener, hs *http.Server) {
	var serving sync.WaitGroup
	defer serving.Wait()
	tick := time.NewTicker(tailnetWatch)
	defer tick.Stop()
	for {
		s.syncTailnet(ctx, l, hs, &serving)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// syncTailnet binds the tailnet listener at each tailnet address it isn't
// bound at yet, and closes it at those the machine no longer has. Off the
// tailnet, it has none. When Tailscale can't say, it leaves the listener as
// it is.
func (s *Server) syncTailnet(ctx context.Context, l Listener, hs *http.Server, serving *sync.WaitGroup) {
	addrs, err := s.tailnetAddrs(ctx)
	if ctx.Err() != nil {
		return
	}
	t := &s.tailnet
	t.mu.Lock()
	defer t.mu.Unlock()
	if err != nil && !errors.Is(err, host.ErrOffTailnet) {
		t.problem = "can't read this machine's tailnet addresses: " + err.Error()
		return
	}
	for addr, ln := range t.bound {
		if !slices.Contains(addrs, addr) {
			ln.Close()
			delete(t.bound, addr)
			s.log.Info("stopped listening", "endpoint", l.Endpoint(), "addr", ln.Addr().String())
		}
	}
	var problems []string
	if err != nil {
		problems = append(problems, err.Error())
	}
	for _, addr := range addrs {
		if t.bound[addr] != nil {
			continue
		}
		ln, err := net.Listen("tcp", net.JoinHostPort(addr.String(), l.Port))
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		t.bound[addr] = ln
		serving.Go(func() {
			// Closing a listener the machine no longer has stops it too.
			if err := hs.Serve(ln); !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
				s.log.Warn("serving the tailnet listener", "addr", ln.Addr().String(), "err", err)
			}
		})
		s.log.Info("listening", "endpoint", l.Endpoint(), "addr", ln.Addr().String(), "admission", l.Admission)
	}
	if problem := strings.Join(problems, "; "); problem != t.problem {
		if problem != "" {
			s.log.Warn("not listening at every tailnet address", "endpoint", l.Endpoint(), "why", problem)
		}
		t.problem = problem
	}
}
