package server

import (
	"context"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"strings"

	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/rpc"
)

// Admission is how a listener decides who may call.
type Admission string

const (
	// PeerCredentials admits local processes running as the server's own
	// user, as the kernel reports the peer of server.sock.
	PeerCredentials Admission = "peer_credentials"
	// TailscaleOwner admits requests Tailscale Serve proxies to serve.sock
	// from the tailnet user who owns this machine.
	TailscaleOwner Admission = "tailscale_owner"
)

// Transports, as Caller.Transport reports them.
const (
	TransportUnix           = "unix"
	TransportTailscaleServe = "tailscale_serve"
)

// The headers Tailscale Serve sets on proxied requests from a tailnet user.
// It strips any the client sent, so they can be trusted on serve.sock, which
// only Tailscale Serve reaches. Nothing else reads them.
const (
	headerTailscaleLogin = "Tailscale-User-Login"
	headerTailscaleName  = "Tailscale-User-Name"
	// headerForwardedFor is the client's tailnet address, as Serve's proxy
	// sets it.
	headerForwardedFor = "X-Forwarded-For"
)

// Listener is one socket the server serves on.
type Listener struct {
	// Path is the socket's path.
	Path      string
	Admission Admission
	// Primary marks the listener local clients should use.
	Primary bool
}

// Endpoint is how server.status names the listener.
func (l Listener) Endpoint() string {
	if l.Admission == TailscaleOwner {
		return "tailnet-serve://" + l.Path
	}
	return "unix://" + l.Path
}

// Caller is who made a call, as the listener's admission established it.
type Caller struct {
	Transport string    `json:"transport" doc:"unix for server.sock, tailscale_serve for serve.sock."`
	Admission Admission `json:"admission" doc:"How the caller was admitted: peer_credentials or tailscale_owner."`
	UID       *int      `json:"uid,omitempty" doc:"The local caller's user ID."`
	PID       int       `json:"pid,omitempty" doc:"The local caller's process ID when it connected."`
	Login     string    `json:"login,omitempty" doc:"The tailnet caller's login."`
	Name      string    `json:"name,omitempty" doc:"The tailnet caller's display name."`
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

// admitOwner admits a request on serve.sock if Tailscale Serve says it comes
// from the tailnet user who owns this machine, from another machine.
//
// A request this machine sends to its own tailnet address carries the
// owner's login whichever local user sent it, so one Serve says comes from
// one of this machine's own tailnet addresses is refused: local callers use
// server.sock, whose peer credentials tell users apart. That relies on Serve
// setting X-Forwarded-For; a request without it is admitted on the login
// alone.
func (s *Server) admitOwner(l Listener, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logins := r.Header.Values(headerTailscaleLogin)
		if len(logins) != 1 || logins[0] == "" {
			writeError(w, http.StatusForbidden, rpc.NewError(rpc.CodeRefused, "serve.sock only admits requests Tailscale Serve proxies from a tailnet user"))
			return
		}
		login := decodeHeaderWord(logins[0])
		tailnet, err := s.host.Tailnet(r.Context())
		if err != nil {
			s.log.Warn("can't resolve this machine's tailnet owner", "err", err)
			writeError(w, http.StatusServiceUnavailable, rpc.Errorf(rpc.CodeUnavailable, "this machine's tailnet owner can't be resolved: %v", err))
			return
		}
		if fromSelf(r, tailnet.Self) {
			s.log.Warn("refused a tailnet request from this machine itself", "login", login)
			writeError(w, http.StatusForbidden, rpc.NewError(rpc.CodeRefused, "serve.sock refuses requests from this machine itself; use the local server.sock (atelier -H local)"))
			return
		}
		if login != tailnet.Owner {
			s.log.Warn("refused a tailnet user who doesn't own this machine", "login", login)
			writeError(w, http.StatusForbidden, rpc.Errorf(rpc.CodeRefused, "only this machine's owner on the tailnet may call it, not %s", login))
			return
		}
		caller := Caller{Transport: TransportTailscaleServe, Admission: TailscaleOwner, Login: login, Name: decodeHeaderWord(r.Header.Get(headerTailscaleName))}
		next.ServeHTTP(w, r.WithContext(withCall(r.Context(), Call{Listener: l, Caller: caller})))
	})
}

// fromSelf reports whether X-Forwarded-For names one of self's tailnet
// addresses.
func fromSelf(r *http.Request, self tailscale.Node) bool {
	for _, v := range r.Header.Values(headerForwardedFor) {
		for _, addr := range strings.Split(v, ",") {
			if ip, err := netip.ParseAddr(strings.TrimSpace(addr)); err == nil && self.HasIP(ip) {
				return true
			}
		}
	}
	return false
}

// decodeHeaderWord decodes a header value Tailscale may have encoded as an
// RFC 2047 word, as it does names that aren't ASCII.
func decodeHeaderWord(v string) string {
	decoded, err := new(mime.WordDecoder).DecodeHeader(v)
	if err != nil {
		return v
	}
	return decoded
}
