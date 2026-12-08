package server

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/rpc"
)

// Admission is how a listener decides who may call.
type Admission string

const (
	// PeerCredentials admits local processes running as the server's own
	// user, as the kernel reports the peer of server.sock.
	PeerCredentials Admission = "peer_credentials"
	// TailscaleOwner admits connections to the tailnet listener from
	// another machine of the tailnet user who owns this one, as `tailscale
	// whois` reports the connection's peer.
	TailscaleOwner Admission = "tailscale_owner"
)

// Transports, as Caller.Transport reports them.
const (
	TransportUnix    = "unix"
	TransportTailnet = "tailnet"
)

// Listener is one place the server listens.
type Listener struct {
	// Path is server.sock's path.
	Path string
	// Port is the tailnet listener's port, which it binds at each of the
	// machine's tailnet addresses.
	Port      string
	Admission Admission
	// Primary marks the listener local clients should use.
	Primary bool
}

// Endpoint is how server.status names the listener: unix://<path>, or
// tailnet://:<port>.
func (l Listener) Endpoint() string {
	if l.Admission == TailscaleOwner {
		return "tailnet://:" + l.Port
	}
	return "unix://" + l.Path
}

// Caller is who made a call, as the listener's admission established it.
type Caller struct {
	Transport string    `json:"transport" doc:"unix for server.sock, tailnet for the tailnet listener."`
	Admission Admission `json:"admission" doc:"How the caller was admitted: peer_credentials or tailscale_owner."`
	UID       *int      `json:"uid,omitempty" doc:"The local caller's user ID."`
	PID       int       `json:"pid,omitempty" doc:"The local caller's process ID when it connected."`
	Login     string    `json:"login,omitempty" doc:"The tailnet caller's login."`
	Name      string    `json:"name,omitempty" doc:"The tailnet caller's display name."`
	Node      string    `json:"node,omitempty" doc:"The MagicDNS name of the machine the tailnet caller called from."`
}

// Call is what the server knows about a call. Handlers read it back with
// CallFromContext.
type Call struct {
	Listener Listener
	Caller   Caller
}

type callKey struct{}

func withCall(ctx context.Context, c Call) context.Context {
	return context.WithValue(ctx, callKey{}, c)
}

// CallFromContext returns the call a request context carries, if any. Calls
// made in process have none.
func CallFromContext(ctx context.Context) (Call, bool) {
	c, ok := ctx.Value(callKey{}).(Call)
	return c, ok
}

// RequireLocal fails with refused unless ctx carries a call a local process
// made on server.sock. It fails closed: a context without a call, such as
// an in-process one, is refused too.
func RequireLocal(ctx context.Context) error {
	if c, ok := CallFromContext(ctx); ok && c.Listener.Admission == PeerCredentials {
		return nil
	}
	return rpc.NewError(rpc.CodeRefused, "only local callers on server.sock may call this")
}

type connCredKey struct{}

type connCred struct {
	cred peerCred
	err  error
}

// peerConnContext records each server.sock connection's peer credentials
// when it's accepted.
func peerConnContext(ctx context.Context, c net.Conn) context.Context {
	cred, err := peerCredentials(c)
	return context.WithValue(ctx, connCredKey{}, connCred{cred, err})
}

// admitPeer admits a request on server.sock if its connection's peer runs as
// uid. It never looks at Tailscale headers.
func (s *Server) admitPeer(l Listener, uid int, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cc, ok := r.Context().Value(connCredKey{}).(connCred)
		switch {
		case !ok || cc.err != nil:
			s.log.Warn("refused a caller whose credentials can't be read", "listener", l.Path, "err", cc.err)
			writeError(w, http.StatusForbidden, rpc.NewError(rpc.CodeRefused, "the caller's credentials can't be read"))
			return
		case cc.cred.UID != uid:
			s.log.Warn("refused a caller running as another user", "listener", l.Path, "uid", cc.cred.UID, "pid", cc.cred.PID)
			writeError(w, http.StatusForbidden, rpc.Errorf(rpc.CodeRefused, "only user %d may use this socket", uid))
			return
		}
		callerUID := cc.cred.UID
		caller := Caller{Transport: TransportUnix, Admission: PeerCredentials, UID: &callerUID, PID: cc.cred.PID}
		next.ServeHTTP(w, r.WithContext(withCall(r.Context(), Call{Listener: l, Caller: caller})))
	})
}

// whoisTimeout bounds asking Tailscale who a connection's peer is.
const whoisTimeout = 5 * time.Second

type connWhoKey struct{}

// verdict is whether the tailnet listener admits a connection: its caller,
// or the status and error that refuse it.
type verdict struct {
	caller Caller
	status int
	err    *rpc.Error
}

// tailnetConnContext gives each tailnet connection the question of who its
// peer is, which is asked once, on its first request, and its answer kept
// for the connection's life: a TCP connection's peer never changes. Asking
// on the first request rather than here keeps a slow `tailscale whois` from
// holding up the accepting of other connections.
func (s *Server) tailnetConnContext(ctx context.Context, c net.Conn) context.Context {
	who := sync.OnceValue(func() verdict { return s.identify(ctx, c.RemoteAddr()) })
	return context.WithValue(ctx, connWhoKey{}, who)
}

// admitOwner admits a request on the tailnet listener if its connection
// comes from another machine of the tailnet user who owns this one. It
// reads who that is from Tailscale, by the connection's address, and never
// from the request's headers.
func (s *Server) admitOwner(l Listener, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		who, ok := r.Context().Value(connWhoKey{}).(func() verdict)
		if !ok {
			writeError(w, http.StatusForbidden, rpc.NewError(rpc.CodeRefused, "the caller's tailnet identity can't be read"))
			return
		}
		v := who()
		if v.err != nil {
			if v.status != http.StatusForbidden {
				// The refusal may pass: let the next request try again on a
				// new connection.
				w.Header().Set("Connection", "close")
			}
			writeError(w, v.status, v.err)
			return
		}
		next.ServeHTTP(w, r.WithContext(withCall(r.Context(), Call{Listener: l, Caller: v.caller})))
	})
}

// identify asks Tailscale who is at addr, a tailnet connection's remote
// address, and admits only another machine of this machine's owner: never
// this machine itself, which any local process or sandboxed app can reach
// at its own tailnet address (local callers use server.sock, whose peer
// credentials tell users apart), a tagged machine, which no user owns, or
// one shared in from another tailnet.
func (s *Server) identify(ctx context.Context, addr net.Addr) verdict {
	refuse := func(msg string, args ...any) verdict {
		return verdict{status: http.StatusForbidden, err: rpc.Errorf(rpc.CodeRefused, msg, args...)}
	}
	ap, err := netip.ParseAddrPort(addr.String())
	if err != nil {
		return refuse("the caller's address, %s, can't be read", addr)
	}
	ip := ap.Addr().Unmap()
	ctx, cancel := context.WithTimeout(ctx, whoisTimeout)
	defer cancel()
	tailnet, err := s.host.Tailnet(ctx)
	if err != nil {
		s.log.Warn("can't resolve this machine's tailnet owner", "err", err)
		return verdict{status: http.StatusServiceUnavailable, err: rpc.Errorf(rpc.CodeUnavailable, "this machine's tailnet owner can't be resolved: %v", err)}
	}
	who, err := s.whois(ctx, ip)
	if err != nil {
		s.log.Warn("refused a tailnet caller Tailscale can't identify", "addr", ip, "err", err)
		return verdict{status: http.StatusServiceUnavailable, err: rpc.Errorf(rpc.CodeUnavailable, "Tailscale can't say who %s is: %v", ip, err)}
	}
	node, login := who.Node, who.UserProfile.LoginName
	switch {
	case isSelf(tailnet.Self, ip, node):
		s.log.Warn("refused a tailnet caller on this machine itself", "addr", ip)
		return refuse("the tailnet listener refuses calls from this machine itself; use the local server.sock (atelier -H local)")
	case len(node.Tags) > 0:
		s.log.Warn("refused a tagged machine", "addr", ip, "node", node.Name, "tags", node.Tags)
		return refuse("%s is a tagged machine, which no tailnet user owns; only this machine's owner may call it", node.Name)
	case node.Sharer != 0:
		s.log.Warn("refused a machine shared in from another tailnet", "addr", ip, "node", node.Name)
		return refuse("%s is shared in from another tailnet; only this machine's owner may call it", node.Name)
	case login != tailnet.Owner || node.User != tailnet.Self.UserID:
		s.log.Warn("refused a tailnet user who doesn't own this machine", "addr", ip, "node", node.Name, "login", login)
		return refuse("only this machine's owner on the tailnet may call it, not %s", login)
	}
	return verdict{caller: Caller{
		Transport: TransportTailnet,
		Admission: TailscaleOwner,
		Login:     login,
		Name:      who.UserProfile.DisplayName,
		Node:      strings.TrimSuffix(node.Name, "."),
	}}
}

// isSelf reports whether a connection from ip, which Tailscale says node
// has, comes from this machine, self.
func isSelf(self tailscale.Node, ip netip.Addr, node *tailscale.WhoIsNode) bool {
	if self.HasIP(ip) || (self.ID != "" && node.StableID == self.ID) {
		return true
	}
	for _, s := range self.TailscaleIPs {
		if a, err := netip.ParseAddr(s); err == nil && node.HasIP(a) {
			return true
		}
	}
	return false
}
