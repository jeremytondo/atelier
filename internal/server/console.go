package server

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// ConsolePath is the only browser route. It has no access to the API mux,
// Unix listener, transfer protocol, manager or notification grants.
const ConsolePath = "/mac-test-console/"

func (s *Server) SetConsole(handler http.Handler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.console = handler
}

func (s *Server) ConsoleAddress() string {
	addresses, _, warning := s.tailnetState()
	if warning != "" || len(addresses) == 0 {
		return ""
	}
	return addresses[0]
}

// ConsoleChanges wakes the active guest when an endpoint changes or
// becomes uncertain, without waiting for the next identity check.
func (s *Server) ConsoleChanges() <-chan struct{} { return s.consoleObservation().Done() }

func (s *Server) consoleObservation() context.Context {
	t := &s.tailnet
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.observation == nil {
		return context.Background() // No listener yet.
	}
	return t.observation
}

// RefreshConsoleAddress requests a fresh observation within the guest's
// retry budget. This does not itself grant access or clear a warning.
func (s *Server) RefreshConsoleAddress() {
	select {
	case s.tailnet.refresh <- struct{}{}:
	default:
	}
}

func (s *Server) consoleEndpoint(address string) int {
	bound, _, warning := s.tailnetState()
	if len(bound) == 0 || bound[0] != address {
		return http.StatusForbidden
	}
	if warning != "" {
		return http.StatusServiceUnavailable
	}
	return http.StatusOK
}

// ConsoleAuthorized reauthenticates both ends of this same connection.
// Never substitute a fresher identity after a node or owner changes.
func (s *Server) ConsoleAuthorized(ctx context.Context) bool {
	return s.ConsoleAccess(ctx) == http.StatusOK
}

// ConsoleAccess distinguishes an unavailable lookup from a changed
// identity. Neither permits input, but only the former can be retried.
func (s *Server) ConsoleAccess(ctx context.Context) int {
	who, ok := ctx.Value(connWhoKey{}).(*connWho)
	if !ok || PersonalNode(ctx) == "" {
		return http.StatusForbidden
	}
	return s.checkConsole(ctx, who, who.local, who.remote, true)
}

// Check before and after the live lookup. A warning during WhoIs also
// suspends access, but cannot override a definitive identity refusal.
func (s *Server) checkConsole(ctx context.Context, who *connWho, local, remote net.Addr, recheck bool) int {
	observation := s.consoleObservation()
	if status := s.consoleEndpoint(who.local.String()); status != http.StatusOK {
		return status
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(observation, cancel)()
	// Only previously admitted connections can wait for a slot. The
	// identity lookup deadline includes time spent waiting.
	v := s.identify(ctx, local, remote, recheck)
	status := s.consoleEndpoint(who.local.String())
	if status == http.StatusForbidden {
		return status
	}
	if v.status == http.StatusServiceUnavailable {
		return v.status
	}
	if v.err != nil || v.caller.Admission != TailscaleOwner || v.binding != who.verdict.binding {
		return http.StatusForbidden
	}
	if observation.Err() != nil {
		return http.StatusServiceUnavailable
	}
	return status
}

func (s *Server) withConsole(l Listener, api http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, ConsolePath) {
			api.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		s.mu.Lock()
		handler := s.console
		s.mu.Unlock()
		who, ok := r.Context().Value(connWhoKey{}).(*connWho)
		if handler == nil || !ok || len(r.Header.Values("Upgrade")) != 0 || r.Method != "GET" && r.Method != "POST" || r.RequestURI != r.URL.Path || r.Host != who.local.String() || r.Host != s.ConsoleAddress() {
			http.NotFound(w, r)
			return
		}
		// Accept top-level navigation, require the exact origin on actions.
		origins := r.Header.Values("Origin")
		if len(origins) > 1 || len(origins) == 1 && origins[0] != "http://"+r.Host || r.Method == "POST" && len(origins) != 1 {
			http.NotFound(w, r)
			return
		}
		first := false
		who.once.Do(func() { first = true; who.verdict = s.identify(r.Context(), who.local, who.remote, false) })
		v := who.verdict
		ctx := withCall(r.Context(), Call{Listener: l, Caller: v.caller})
		if v.err != nil || v.caller.Admission != TailscaleOwner || PersonalNode(ctx) == "" || !first && !s.ConsoleAuthorized(ctx) {
			w.Header().Set("Connection", "close")
			http.NotFound(w, r)
			return
		}
		handler.ServeHTTP(w, r.WithContext(ctx))
	})
}

// ConsoleViewer binds a raw viewer to the same personal device, receiver
// and owner as the control request. Its TCP port is independent of HTTP.
// Recheck both bindings after admission, even after the browser closes.
func (s *Server) ConsoleViewer(ctx context.Context, c net.Conn) func(context.Context) int {
	who, ok := ctx.Value(connWhoKey{}).(*connWho)
	if !ok || PersonalNode(ctx) == "" {
		return nil
	}
	control, err := netip.ParseAddrPort(who.local.String())
	local, e := netip.ParseAddrPort(c.LocalAddr().String())
	if err != nil || e != nil || control.Addr() != local.Addr() {
		return nil
	}
	if s.checkConsole(ctx, who, c.LocalAddr(), c.RemoteAddr(), false) != http.StatusOK {
		return nil
	}
	return func(ctx context.Context) int {
		return s.checkConsole(ctx, who, c.LocalAddr(), c.RemoteAddr(), true)
	}
}
