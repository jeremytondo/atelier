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

// ConsoleAuthorized reauthenticates both ends of this same connection.
// Never substitute a fresher identity after a node or owner changes.
func (s *Server) ConsoleAuthorized(ctx context.Context) bool {
	return s.ConsoleAccess(ctx) == http.StatusOK
}

// ConsoleAccess distinguishes an unavailable lookup from a changed
// identity. Neither permits input, but only the former can be retried.
func (s *Server) ConsoleAccess(ctx context.Context) int {
	who, ok := ctx.Value(connWhoKey{}).(*connWho)
	if !ok || PersonalNode(ctx) == "" || who.local.String() != s.ConsoleAddress() {
		return http.StatusForbidden
	}
	if status, e := s.recheckTailnet(ctx, false); e != nil {
		return status
	}
	return http.StatusOK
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
		if handler == nil || !ok || r.Method != "GET" && r.Method != "POST" || r.RequestURI != r.URL.Path || r.Host != who.local.String() || r.Host != s.ConsoleAddress() {
			http.NotFound(w, r)
			return
		}
		// Accept top-level navigation, never cross-origin scripted upgrades.
		origins := r.Header.Values("Origin")
		if len(origins) > 1 || len(origins) == 1 && origins[0] != "http://"+r.Host || (r.Method == "POST" || r.Header.Get("Upgrade") != "") && len(origins) != 1 {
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
	if !ok || PersonalNode(ctx) == "" || who.local.String() != s.ConsoleAddress() {
		return nil
	}
	control, err := netip.ParseAddrPort(who.local.String())
	local, e := netip.ParseAddrPort(c.LocalAddr().String())
	if err != nil || e != nil || control.Addr() != local.Addr() {
		return nil
	}
	check := func(ctx context.Context) int {
		v := s.identify(ctx, c.LocalAddr(), c.RemoteAddr(), false)
		if who.local.String() != s.ConsoleAddress() {
			return http.StatusForbidden
		}
		if v.status == http.StatusServiceUnavailable {
			return v.status
		}
		if v.err != nil || v.caller.Admission != TailscaleOwner || v.binding != who.verdict.binding {
			return http.StatusForbidden
		}
		return http.StatusOK
	}
	if check(ctx) != http.StatusOK {
		return nil
	}
	return check
}
