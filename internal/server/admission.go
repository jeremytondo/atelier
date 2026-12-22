package server

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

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
	TailscaleOwner   Admission = "tailscale_owner"
	TailscaleManager Admission = "tailscale_manager"
	TailscaleNotify  Admission = "tailscale_notify"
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
	Admission Admission `json:"admission" doc:"How the caller was admitted: peer_credentials, tailscale_owner, tailscale_manager or tailscale_notify."`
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

// isLocal requires a call admitted on server.sock. In-process calls
// without a listener do not have local access.
func isLocal(ctx context.Context) bool {
	c, ok := CallFromContext(ctx)
	return ok && c.Listener.Admission == PeerCredentials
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

// identifyTimeout bounds identifying a tailnet connection's caller:
// reading this machine's tailnet owner, then asking Tailscale who's at the
// connection's address.
const identifyTimeout = 5 * time.Second

// maxIdentifying bounds concurrent identity probes across all connections.
const maxIdentifying = 8

// Established WebSocket calls can wait briefly for a probe slot when a
// burst fills the pool. This only bounds queueing, not the probe itself.
const wsIdentityWait = 500 * time.Millisecond

type connWhoKey struct{}

// connWho pins a connection to its initial authenticated identity. A later
// check may deny access, but never upgrades or replaces that identity.
type connWho struct {
	local, remote net.Addr
	once          sync.Once
	verdict       verdict
}

// verdict is whether the tailnet listener admits a connection: its caller,
// or the status and error that refuse it.
type verdict struct {
	binding tailnetBinding
	caller  Caller
	status  int
	err     *rpc.Error
}

// Names are display metadata. A change to either stable node or the
// authenticated owner invalidates even a previously personal connection.
// For a tagged receiver the policy also pins the personal manager.
type tailnetBinding struct {
	receiver, peer string
	ownerID        int64
	owner          string
	policy         FleetPolicy
}

// tailnetConnContext gives each tailnet connection its connWho. Identifying
// the caller on its first request rather than here keeps a slow `tailscale
// whois` from holding up the accepting of other connections.
func tailnetConnContext(ctx context.Context, c net.Conn) context.Context {
	return context.WithValue(ctx, connWhoKey{}, &connWho{local: c.LocalAddr(), remote: c.RemoteAddr()})
}

// A change of admission requires a fresh connection even when the new
// identity would be allowed. Local socket calls have no tailnet binding.
func (s *Server) recheckTailnet(ctx context.Context, delivering bool) (int, *rpc.Error) {
	who, ok := ctx.Value(connWhoKey{}).(*connWho)
	if !ok {
		return 0, nil
	}
	v := s.identify(ctx, who.local, who.remote, delivering)
	if v.status == http.StatusServiceUnavailable {
		return v.status, rpc.NewError(rpc.CodeUnavailable, "cannot verify tailnet access right now")
	}
	if v.err != nil || v.binding != who.verdict.binding || v.caller.Admission != who.verdict.caller.Admission {
		return http.StatusForbidden, rpc.NewError(rpc.CodeRefused, "tailnet identity or grant changed")
	}
	return 0, nil
}

// admitOwner admits personal peers and explicitly granted connections
// by Tailscale identity. Headers never establish a caller's identity.
func (s *Server) admitOwner(l Listener, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		who, ok := r.Context().Value(connWhoKey{}).(*connWho)
		if !ok {
			writeError(w, http.StatusForbidden, rpc.NewError(rpc.CodeRefused, "the caller's tailnet identity can't be read"))
			return
		}
		if status, e := s.checkTailnetRequest(r, who.local); e != nil {
			writeError(w, status, e)
			return
		}
		// The request's context ends if the caller goes away meanwhile.
		first := false
		who.once.Do(func() {
			first = true
			who.verdict = s.identify(r.Context(), who.local, who.remote, false)
		})
		v := who.verdict
		// POST /rpc rechecks after reading the body, just before dispatch.
		if !first && v.err == nil && r.Method != http.MethodPost {
			v.status, v.err = s.recheckTailnet(r.Context(), false)
		}
		if v.err != nil {
			// A subsequent request may have a new grant.
			w.Header().Set("Connection", "close")
			writeError(w, v.status, v.err)
			return
		}
		next.ServeHTTP(w, r.WithContext(withCall(r.Context(), Call{Listener: l, Caller: v.caller})))
	})
}

// checkTailnetRequest refuses a request no Atelier client sends: one a
// browser sent, with an Origin or Sec-Fetch-Site header, or one whose Host
// isn't this machine's MagicDNS name, its short name, or a tailnet address
// the listener is bound at. A web page that rebinds its own name to this
// machine's address, in the owner's browser on another of their machines,
// would otherwise pass as the owner.
func (s *Server) checkTailnetRequest(r *http.Request, local net.Addr) (int, *rpc.Error) {
	if r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "" {
		return http.StatusForbidden, rpc.NewError(rpc.CodeRefused, "the tailnet listener refuses requests from web pages")
	}
	misdirected := func() (int, *rpc.Error) {
		return http.StatusMisdirectedRequest, rpc.Errorf(rpc.CodeRefused, "the tailnet listener answers only to this machine's MagicDNS name or tailnet address, not %q", r.Host)
	}
	name, port := r.Host, ""
	if h, p, err := net.SplitHostPort(r.Host); err == nil {
		name, port = h, p
	} else {
		name = strings.TrimSuffix(strings.TrimPrefix(name, "["), "]")
	}
	localAP, err := netip.ParseAddrPort(local.String())
	if err != nil || (port != "" && port != strconv.Itoa(int(localAP.Port()))) {
		return misdirected()
	}
	if ip, err := netip.ParseAddr(name); err == nil {
		if ip.Unmap() == localAP.Addr().Unmap() || s.tailnetBound(ip) {
			return 0, nil
		}
		return misdirected()
	}
	ctx, cancel := context.WithTimeout(r.Context(), identifyTimeout)
	defer cancel()
	tailnet, err := s.host.Tailnet(ctx)
	if err != nil {
		return http.StatusServiceUnavailable, rpc.Errorf(rpc.CodeUnavailable, "this machine's MagicDNS name can't be read to check Host %q: %v; use its tailnet address", r.Host, err)
	}
	name = strings.ToLower(strings.TrimSuffix(name, "."))
	dns := strings.ToLower(strings.TrimSuffix(tailnet.Self.DNSName, "."))
	short, _, _ := strings.Cut(dns, ".")
	if dns == "" || (name != dns && name != short) {
		return misdirected()
	}
	return 0, nil
}

// New connections and HTTP dispatch never queue. WebSocket dispatch
// gets a short wait. Protected deliveries and live console rechecks
// retain the full lookup deadline.
func (s *Server) acquireIdentitySlot(ctx context.Context, delivering bool) bool {
	if !delivering {
		select {
		case s.identifying <- struct{}{}:
			return true
		default:
		}
		if wsCallFromContext(ctx) == nil {
			return false
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, wsIdentityWait)
		defer cancel()
	}
	select {
	case s.identifying <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

// identify refuses self and shared nodes. Tagged nodes in either
// direction require a matching receiver-side grant.
func (s *Server) identify(ctx context.Context, local, remote net.Addr, delivering bool) verdict {
	refuse := func(msg string, args ...any) verdict {
		return verdict{status: http.StatusForbidden, err: rpc.Errorf(rpc.CodeRefused, msg, args...)}
	}
	unavailable := func(msg string, args ...any) verdict {
		return verdict{status: http.StatusServiceUnavailable, err: rpc.Errorf(rpc.CodeUnavailable, msg, args...)}
	}
	selfRefusal := "the tailnet listener refuses calls from this machine itself; use the local server.sock (atelier --host @self)"
	remoteAP, err := netip.ParseAddrPort(remote.String())
	if err != nil {
		return refuse("the caller's address, %s, can't be read", remote)
	}
	ip := remoteAP.Addr().Unmap()
	// This machine dials its own tailnet listener from an address it's
	// bound at, whatever Tailscale has cached.
	localAP, err := netip.ParseAddrPort(local.String())
	sameAddr := (err == nil && ip == localAP.Addr().Unmap()) || s.tailnetBound(ip)
	if sameAddr && !(s.loopbackPeers && ip.IsLoopback()) {
		s.log.Warn("refused a tailnet caller on this machine itself", "addr", ip)
		return refuse("%s", selfRefusal)
	}
	ctx, cancel := context.WithTimeout(ctx, identifyTimeout)
	defer cancel()
	if !s.acquireIdentitySlot(ctx, delivering) {
		return unavailable("the server is busy identifying other tailnet callers; try again")
	}
	defer func() { <-s.identifying }()
	tailnet, err := s.host.ReadTailnet(ctx)
	if err != nil {
		s.log.Warn("can't resolve this machine's tailnet owner", "err", err)
		return unavailable("this machine's tailnet owner can't be resolved: %v", err)
	}
	who, err := s.whois(ctx, ip)
	if err != nil {
		s.log.Warn("refused a tailnet caller Tailscale can't identify", "addr", ip, "err", err)
		return unavailable("Tailscale can't say who %s is: %v", ip, err)
	}
	if who.Node == nil || who.UserProfile == nil || who.Node.StableID == "" || tailnet.Self.ID == "" || who.Node.User != who.UserProfile.ID || tailnet.Self.ShareeNode {
		return refuse("missing or inconsistent tailnet identity")
	}
	node, login := who.Node, who.UserProfile.LoginName
	if node.Sharer != 0 || node.StableID == tailnet.Self.ID {
		return refuse("shared or self identity refused. Use server.sock locally")
	}
	binding := tailnetBinding{
		receiver: tailnet.Self.ID, peer: node.StableID,
		ownerID: tailnet.Self.UserID, owner: tailnet.Owner,
	}
	if len(tailnet.Self.Tags) > 0 || len(node.Tags) > 0 {
		binding.policy = s.Policy()
		access := binding.policy.grants(&tailnet.Self, who)
		if access == "" {
			return refuse("no grant for this tailnet identity")
		}
		return verdict{binding: binding, caller: Caller{Transport: TransportTailnet, Admission: access, Node: strings.TrimSuffix(node.Name, ".")}}
	}
	switch {
	case login == "" || node.User <= 0 || login != tailnet.Owner || node.User != tailnet.Self.UserID:
		s.log.Warn("refused a tailnet user who doesn't own this machine", "addr", ip, "node", node.Name, "login", login)
		return refuse("only this machine's owner on the tailnet may call it, not %s", login)
	}
	return verdict{binding: binding, caller: Caller{
		Transport: TransportTailnet,
		Admission: TailscaleOwner,
		Login:     login,
		Name:      who.UserProfile.DisplayName,
		Node:      strings.TrimSuffix(node.Name, "."),
	}}
}

// PersonalNode returns the authenticated personal node, never a reported
// hostname, relay parameter, notify peer or tagged management identity.
func PersonalNode(ctx context.Context) string {
	call, ok := CallFromContext(ctx)
	if !ok {
		return ""
	}
	if call.Caller.Admission == PeerCredentials && isLocal(ctx) {
		return "@self"
	}
	who, ok := ctx.Value(connWhoKey{}).(*connWho)
	if ok && call.Caller.Admission == TailscaleOwner && who.verdict.caller.Admission == TailscaleOwner && who.verdict.err == nil {
		return who.verdict.binding.peer
	}
	return ""
}
