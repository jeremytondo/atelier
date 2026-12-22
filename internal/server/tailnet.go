package server

import (
	"context"
	"errors"
	"fmt"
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
	// warning says why the addresses can't be read now, while the listener
	// stays bound where it was.
	warning string

	// The single attended guest can request an early probe while paused.
	// A change also interrupts any slow identity checks using the old state.
	refresh     chan struct{}
	observation context.Context
	invalidate  context.CancelFunc
}

// tailnetState is the tailnet listener's bound addresses, as host:port, why
// it isn't bound at every tailnet address, if it isn't, and why it can't
// tell, if it can't.
func (s *Server) tailnetState() (addrs []string, problem, warning string) {
	t := &s.tailnet
	t.mu.Lock()
	defer t.mu.Unlock()
	addrs = make([]string, 0, len(t.bound))
	for _, ln := range t.bound {
		addrs = append(addrs, ln.Addr().String())
	}
	slices.Sort(addrs)
	return addrs, t.problem, t.warning
}

// tailnetBound reports whether the tailnet listener is bound at ip.
func (s *Server) tailnetBound(ip netip.Addr) bool {
	t := &s.tailnet
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.bound[ip.Unmap()] != nil
}

// startTailnet binds the tailnet listener at the machine's tailnet
// addresses, serving them with hs, and then follows them every
// tailnetWatch until the server shuts down.
func (s *Server) startTailnet(l Listener, hs *http.Server) {
	s.tailnet.refresh = make(chan struct{}, 1)
	s.syncTailnet(s.ctx, l, hs)
	s.serving.Go(func() {
		tick := time.NewTicker(tailnetWatch)
		defer tick.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-tick.C:
			case <-s.tailnet.refresh:
			}
			s.syncTailnet(s.ctx, l, hs)
		}
	})
}

// syncTailnet binds the tailnet listener at each tailnet address it isn't
// bound at yet, and closes it at those the machine no longer has. Off the
// tailnet, it has none. When Tailscale can't say, it leaves the listener as
// it is.
func (s *Server) syncTailnet(ctx context.Context, l Listener, hs *http.Server) {
	addrs, err := s.tailnetAddrs(ctx)
	if ctx.Err() != nil {
		return
	}
	t := &s.tailnet
	t.mu.Lock()
	defer t.mu.Unlock()
	if err != nil && !errors.Is(err, host.ErrOffTailnet) {
		why := "can't read this machine's tailnet addresses: " + err.Error()
		if len(t.bound) > 0 {
			s.setTailnetWarning(l, why+"; it stays where it's bound")
		} else {
			s.setTailnetProblem(l, why)
		}
		return
	}
	s.setTailnetWarning(l, "")
	for addr, ln := range t.bound {
		if !slices.Contains(addrs, addr) {
			delete(t.bound, addr)
			t.notifyChange()
			ln.Close()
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
		t.notifyChange()
		s.serving.Go(func() { s.serveTailnet(l, hs, addr, ln) })
		s.log.Info("listening", "endpoint", l.Endpoint(), "addr", ln.Addr().String(), "admission", l.Admission)
	}
	s.setTailnetProblem(l, strings.Join(problems, "; "))
}

// serveTailnet serves the tailnet listener at addr until it's closed. When
// it stops on its own, the address is let go, so the next look binds it
// again.
func (s *Server) serveTailnet(l Listener, hs *http.Server, addr netip.Addr, ln net.Listener) {
	err := hs.Serve(ln)
	t := &s.tailnet
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.bound[addr] != ln {
		return // closed when the machine let go of addr
	}
	delete(t.bound, addr)
	t.notifyChange()
	ln.Close()
	if !errors.Is(err, http.ErrServerClosed) {
		s.setTailnetProblem(l, fmt.Sprintf("serving %s stopped (%v); it's bound again within %s", ln.Addr(), err, tailnetWatch))
	}
}

// setTailnetProblem records why the tailnet listener isn't bound at every
// tailnet address, logging a new one. The caller holds s.tailnet.mu.
func (s *Server) setTailnetProblem(l Listener, problem string) {
	if problem == s.tailnet.problem {
		return
	}
	if problem != "" {
		s.log.Warn("not listening at every tailnet address", "endpoint", l.Endpoint(), "why", problem)
	}
	s.tailnet.problem = problem
}

// setTailnetWarning records why the tailnet addresses can't be read now,
// logging a new reason. The caller holds s.tailnet.mu.
func (s *Server) setTailnetWarning(l Listener, warning string) {
	if warning == s.tailnet.warning {
		return
	}
	if warning != "" {
		s.log.Warn("can't follow the tailnet addresses", "endpoint", l.Endpoint(), "why", warning)
	}
	s.tailnet.warning = warning
	s.tailnet.notifyChange()
}

func (t *tailnetListener) notifyChange() {
	if t.invalidate != nil {
		t.invalidate()
	}
	t.observation, t.invalidate = context.WithCancel(context.Background())
}
