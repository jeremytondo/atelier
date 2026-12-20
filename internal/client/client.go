// Package client talks to an Atelier server: the one on this machine over
// server.sock, or a tailnet peer's over its tailnet listener.
//
// Call errors are or wrap an *rpc.Error, except when the caller canceled
// the context. A *ConnectionError distinguishes a lost connection or
// transport timeout from a reply with the same RPC error code.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/socket"
)

// ServerEnv is obsolete. Refuse it rather than accidentally running locally.
const ServerEnv = "ATELIER_SERVER"

// maxResponse bounds a response body or WebSocket message the client reads,
// unless SetReadLimit says otherwise.
const maxResponse = 64 << 20

// Target is a server to talk to.
type Target struct {
	// Optional destination constraints. They never grant access.
	HostID, NodeID string
	// Endpoint names the server in messages: unix:///path for a socket, or
	// the base URL, such as http://ws1.tailnet.ts.net:8443.
	Endpoint string
	// Socket is the Unix socket's path, for a socket target.
	Socket string
	// base is the URL the routes hang off.
	base string
}

// hostName matches a host name.
var hostName = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*$`)

// portNumber matches a port.
var portNumber = regexp.MustCompile(`^[0-9]{1,5}$`)

// statusTimeout bounds reading Tailscale's status to resolve a host.
const statusTimeout = 3 * time.Second

// Resolve turns an internal server address into a target:
//
//   - "" or "local": this machine's server.sock, at socket.DefaultPath
//     (which honors ATELIER_SOCKET)
//   - unix:///path: the socket at path
//   - a tailnet host name or IP address (IPv6 bare or in brackets),
//     optionally with a port: the peer's tailnet listener, in plain HTTP
//     over the tailnet, at http://<name>:8443. A short name such as ws1 is
//     expanded to ws1.<tailnet>.ts.net with this machine's MagicDNS suffix,
//     from `tailscale status --json`, so it resolves whatever the system's
//     DNS search domains are. A name with dots, or an address, is used as
//     is.
//   - an https:// or http:// URL: that URL, as is
//
// Its errors are *rpc.Error: bad_request for a malformed server address, and
// unavailable when Tailscale's status, which a short name needs, can't be
// read.
func Resolve(ctx context.Context, host string) (Target, error) {
	return resolve(ctx, host, tailscale.ReadStatus)
}

// IsLocal reports whether an internal address names
// this machine's server over its local socket: it's empty, only
// whitespace, or local.
func IsLocal(host string) bool {
	host = strings.TrimSpace(host)
	return host == "" || host == "local"
}

func resolve(ctx context.Context, host string, status func(context.Context) (tailscale.Status, error)) (Target, error) {
	host = strings.TrimSpace(host)
	switch {
	case IsLocal(host):
		path, err := socket.DefaultPath()
		if err != nil {
			return Target{}, err
		}
		return socketTarget(path), nil
	case strings.HasPrefix(host, "unix://"):
		path := strings.TrimPrefix(host, "unix://")
		if !strings.HasPrefix(path, "/") {
			return Target{}, rpc.Errorf(rpc.CodeBadRequest, "server %q: a unix:// target needs an absolute path, as in unix:///run/user/1000/atelier/server.sock", host)
		}
		return socketTarget(path), nil
	case strings.Contains(host, "://"):
		u, err := url.Parse(host)
		if err != nil {
			return Target{}, rpc.Errorf(rpc.CodeBadRequest, "server %q: %v", host, err)
		}
		if u.Scheme != "https" && u.Scheme != "http" || u.Hostname() == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
			return Target{}, badServer(host)
		}
		base := strings.TrimRight(u.String(), "/")
		return Target{Endpoint: base, base: base}, nil
	default:
		name, port, ok := splitPeer(host)
		if !ok {
			return Target{}, badServer(host)
		}
		name, err := magicDNSName(ctx, name, status)
		if err != nil {
			return Target{}, err
		}
		base := "http://" + net.JoinHostPort(name, port)
		return Target{Endpoint: base, base: base}, nil
	}
}

func badServer(host string) error {
	return rpc.Errorf(rpc.CodeBadRequest, "server %q: use --host NAME for a host name, or --endpoint with an absolute socket path, URL, IP address, dotted name or host:port", host)
}

// splitPeer checks a host name or IP address, with an optional port, and
// splits it, defaulting the port to socket.TailnetPort.
func splitPeer(host string) (name, port string, ok bool) {
	name, port, err := net.SplitHostPort(host)
	if err != nil {
		// No port: ws1, 100.64.0.1, fd7a:115c:a1e0::1 or [fd7a:115c:a1e0::1].
		name, port = host, socket.TailnetPort
		if strings.HasPrefix(host, "[") {
			if !strings.HasSuffix(host, "]") {
				return "", "", false
			}
			name = host[1 : len(host)-1]
		}
	}
	if !portNumber.MatchString(port) {
		return "", "", false
	}
	addr, err := netip.ParseAddr(name)
	switch {
	case err == nil && addr.Zone() == "":
	case err != nil && hostName.MatchString(name) && !strings.HasPrefix(host, "["):
	default:
		return "", "", false
	}
	return name, port, true
}

// magicDNSName is the name to dial a peer named name at: name itself if
// it's an IP address or has dots, or else name with this machine's MagicDNS
// suffix.
func magicDNSName(ctx context.Context, name string, status func(context.Context) (tailscale.Status, error)) (string, error) {
	if _, err := netip.ParseAddr(name); err == nil || strings.Contains(name, ".") {
		return name, nil
	}
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	st, err := status(ctx)
	if err != nil {
		return "", rpc.Errorf(rpc.CodeUnavailable, "can't read Tailscale's status to find %s's MagicDNS name (%v); pass the full name, such as %s.<tailnet>.ts.net, or its tailnet address", name, err, name)
	}
	if !st.Running() {
		return "", rpc.Errorf(rpc.CodeUnavailable, "Tailscale isn't running here (its state is %q), so %q can't be expanded to its MagicDNS name; pass the full name, such as %s.<tailnet>.ts.net, or its tailnet address", st.BackendState, name, name)
	}
	if st.MagicDNSSuffix == "" {
		return "", rpc.Errorf(rpc.CodeUnavailable, "Tailscale doesn't report a MagicDNS suffix (is MagicDNS on?), so %q can't be expanded; pass the full name, such as %s.<tailnet>.ts.net, or its tailnet address", name, name)
	}
	return name + "." + st.MagicDNSSuffix, nil
}

func socketTarget(path string) Target {
	return Target{Endpoint: "unix://" + path, Socket: path, base: "http://atelier"}
}

// Client calls one server's API.
type Client struct {
	target Target
	http   *http.Client
	limit  int64
	nextID atomic.Int64
}

// New returns a client for target. Contexts bound each call, including
// connecting.
func New(target Target) *Client {
	var transport *http.Transport
	if target.Socket != "" {
		transport = &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return new(net.Dialer).DialContext(ctx, "unix", target.Socket)
			},
		}
	} else {
		// Only ctx bounds connecting: drop the default transport's own dial
		// and TLS handshake timeouts, which would override --request-timeout. A peer
		// is reached over the tailnet, never through $HTTP_PROXY, which
		// would see plain-HTTP calls, and a peer would refuse them anyway.
		transport = http.DefaultTransport.(*http.Transport).Clone()
		transport.DialContext = new(net.Dialer).DialContext
		transport.TLSHandshakeTimeout = 0
		transport.Proxy = nil
	}
	return &Client{target: target, limit: maxResponse, http: &http.Client{
		Transport: transport,
		// A redirect could send the request somewhere else; report it instead.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// SetReadLimit bounds each response body and event message the client reads
// to n bytes; a larger one fails the call, or ends the stream. Set it before
// using the client.
func (c *Client) SetReadLimit(n int64) { c.limit = n }

// Target is the server the client calls.
func (c *Client) Target() Target { return c.target }

// ForHost constrains requests to a verified destination.
func (c *Client) ForHost(id string) *Client {
	t := c.target
	t.HostID = id
	return &Client{target: t, http: c.http, limit: c.limit}
}

// Close releases the client's idle connections.
func (c *Client) Close() { c.http.CloseIdleConnections() }

// LostReply marks a POST that may have reached dispatch but for which no
// trustworthy RPC reply arrived. A method's own error is never a LostReply.
type LostReply struct{ Err error }

func (e *LostReply) Error() string { return e.Err.Error() }
func (e *LostReply) Unwrap() error { return e.Err }

// Call calls method over POST /rpc with params, a JSON object or empty for
// {}, and returns its result.
func (c *Client) Call(ctx context.Context, method string, params json.RawMessage) (result json.RawMessage, callErr error) {
	if len(bytes.TrimSpace(params)) == 0 {
		params = json.RawMessage("{}")
	}
	revision := c.wireRevision(ctx, method, params)
	id := c.id()
	body, err := json.Marshal(rpc.Request{JSONRPC: "2.0", ID: id, Method: method, Params: params})
	if err != nil {
		return nil, rpc.Errorf(rpc.CodeBadRequest, "encoding the request: %v", err)
	}
	// Cancellation or a deadline can return from Do before the writer reports completion.
	// Once we have a connection, the POST may have reached the server.
	var connected atomic.Bool
	replied := false
	defer func() {
		if callErr != nil && !replied && connected.Load() {
			callErr = &LostReply{callErr}
		}
	}()
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.target.base+"/rpc", bytes.NewReader(body))
	if err != nil {
		return nil, rpc.Errorf(rpc.CodeBadRequest, "%v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	c.headers(req.Header, revision)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, c.transportError(ctx, err, connected.Load())
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, c.limit+1))
	if err != nil {
		return nil, c.transportError(ctx, err, true)
	}
	if int64(len(data)) > c.limit {
		return nil, rpc.Errorf(rpc.CodeUnavailable, "%s answered %s with more than %d bytes; the request may have taken effect", c.target.Endpoint, method, c.limit)
	}
	r, ok := decodeEnvelope(data).response(id, resp.StatusCode)
	if !ok || (r.Error == nil && resp.StatusCode/100 != 2) {
		return nil, c.invalidReply(fmt.Sprintf("HTTP %d", resp.StatusCode))
	}
	replied = true
	if r.Error != nil {
		return nil, r.Error
	}
	return r.Result, nil
}

func (c *Client) id() json.RawMessage {
	return json.RawMessage(fmt.Sprint(c.nextID.Add(1)))
}

// Match keys exactly and distinguish an absent field from an explicit null.
type envelope map[string]json.RawMessage

func decodeEnvelope(data []byte) envelope {
	fields, ok := rpc.DecodeObject(data)
	var version string
	if !ok || json.Unmarshal(fields["jsonrpc"], &version) != nil || version != "2.0" {
		return nil
	}
	return fields
}

// Check the response separately from the method's result. New fields from
// a newer server are fine, but a request cannot be a reply.
func (fields envelope) response(id json.RawMessage, status int) (rpc.Response, bool) {
	if fields["method"] != nil || fields["id"] == nil || (fields["result"] == nil) == (fields["error"] == nil) {
		return rpc.Response{}, false
	}
	r := rpc.Response{JSONRPC: "2.0", ID: fields["id"], Result: fields["result"]}
	if raw := fields["error"]; raw != nil {
		r.Error = decodeError(raw)
		if r.Error == nil {
			return rpc.Response{}, false
		}
		if string(r.ID) == "null" {
			return r, preDispatchError(status, r.Error)
		}
	}
	return r, bytes.Equal(r.ID, id)
}

// Only protocol errors and the server's specific pre-dispatch failures
// (including a refused WebSocket upgrade) can be trusted without a call ID.
func preDispatchError(status int, e *rpc.Error) bool {
	if protocolError(e.Code) {
		return e.Data.Code == rpc.CodeBadRequest
	}
	var want rpc.ErrorCode
	switch status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType:
		want = rpc.CodeBadRequest
	case http.StatusForbidden, http.StatusMisdirectedRequest:
		want = rpc.CodeRefused
	case http.StatusServiceUnavailable:
		want = rpc.CodeUnavailable
	default:
		return false
	}
	return e.Data.Code == want && e.Code == rpc.NewError(want, "").Code
}

func protocolError(code int) bool {
	return code == -32700 || code == -32600
}

// A server may omit Atelier hints or use an error code we don't know yet.
func decodeError(raw json.RawMessage) *rpc.Error {
	e, data := rpc.DecodeErrorFields(raw)
	if e == nil {
		return nil
	}
	e.Data.Code = rpc.CodeInternal
	if protocolError(e.Code) {
		e.Data.Code = rpc.CodeBadRequest
	}
	if data == nil {
		return e
	}
	var name rpc.ErrorCode
	if json.Unmarshal(data["code"], &name) == nil && name != "" {
		if !name.Known() {
			name = rpc.CodeInternal
		}
		e.Data.Code = name
	}
	_ = json.Unmarshal(data["field"], &e.Data.Field)
	_ = json.Unmarshal(data["acceptance"], &e.Data.Acceptance)
	_ = json.Unmarshal(data["target"], &e.Data.Target)
	_ = json.Unmarshal(data["host_id"], &e.Data.HostID)
	_ = json.Unmarshal(data["job_id"], &e.Data.JobID)
	_ = json.Unmarshal(data["state_check"], &e.Data.StateCheck)
	return e
}

func (c *Client) invalidReply(transport string) error {
	return rpc.Errorf(rpc.CodeUnavailable, "%s returned an invalid or mismatched JSON-RPC response over %s; the request may have taken effect", c.target.Endpoint, transport)
}

// ConnectionError marks a connection failure observed by the client.
// A peer's own unavailable or timeout error says nothing about the link.
type ConnectionError struct {
	Err *rpc.Error
}

func (e *ConnectionError) Error() string { return e.Err.Error() }
func (e *ConnectionError) Unwrap() error { return e.Err }

// A transport can also fail while parsing a response or enforcing a size
// limit. Only mark errors that indicate a lost or unreachable connection.
func connectionFailure(cause error, report *rpc.Error) error {
	var dns *net.DNSError
	if errors.As(cause, &dns) && (dns.IsTemporary || dns.IsTimeout) {
		return &ConnectionError{Err: report}
	}
	for _, err := range []error{
		syscall.EHOSTDOWN, syscall.ENETDOWN, syscall.ENETRESET,
		io.EOF, io.ErrUnexpectedEOF, net.ErrClosed, os.ErrNotExist,
		syscall.ECONNREFUSED, syscall.ECONNRESET, syscall.ECONNABORTED,
		syscall.EPIPE, syscall.ENETUNREACH, syscall.EHOSTUNREACH,
	} {
		if errors.Is(cause, err) {
			return &ConnectionError{Err: report}
		}
	}
	return report
}

// transportError reports timeouts and other connection failures, warning
// when the request could have reached the server. A canceled ctx returns
// its error as is.
func (c *Client) transportError(ctx context.Context, err error, sent bool) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	var warning string
	if sent {
		warning = "; the request may have taken effect"
	}
	var netErr net.Error
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) || errors.As(err, &netErr) && netErr.Timeout() {
		return &ConnectionError{Err: rpc.Errorf(rpc.CodeTimeout, "%s didn't answer in time%s", c.target.Endpoint, warning)}
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	if sent {
		return connectionFailure(err, rpc.Errorf(rpc.CodeUnavailable, "reading the reply from %s: %v%s", c.target.Endpoint, err, warning))
	}
	msg := fmt.Sprintf("can't reach the Atelier server at %s: %v", c.target.Endpoint, err)
	if c.target.Socket != "" && (errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED)) {
		msg += "; is it running? Check with `atelier server status`, and start it with `atelier server install` (as a service) or `atelier server run`"
	}
	return connectionFailure(err, rpc.NewError(rpc.CodeUnavailable, msg))
}

// Use the oldest sufficient revision for each call, including discovery
// of a single method. Only a full catalog spans both contracts. Read the
// server's range first so revision 10 servers still report writable methods
// as available. Never probe by retrying a change.
func (c *Client) wireRevision(ctx context.Context, method string, params json.RawMessage) int {
	method, params = rpc.CallTarget(method, params)
	switch method {
	case "help.method":
		var p rpc.HelpMethodParams
		if json.Unmarshal(params, &p) == nil {
			return rpc.DiscoveryRevision(ctx, rpc.MinRevision(p.Method))
		}
	case "help.all":
		var status struct {
			Revision int `json:"api_revision"`
		}
		raw, err := c.Call(ctx, "server.status", nil)
		if err == nil && json.Unmarshal(raw, &status) == nil && status.Revision >= rpc.APIMinRevision {
			return rpc.DiscoveryRevision(ctx, min(status.Revision, rpc.APIRevision))
		}
		return rpc.DiscoveryRevision(ctx, rpc.APIMinRevision)
	}
	return rpc.MinRevision(method)
}

func (c *Client) headers(h http.Header, revision int) {
	h.Set(rpc.RevisionHeader, strconv.Itoa(revision))
	if c.target.HostID != "" {
		h.Set(rpc.HostHeader, c.target.HostID)
	}
	if c.target.NodeID != "" {
		h.Set(rpc.NodeHeader, c.target.NodeID)
	}
}

// Endpoint never expands a short name or consults a default.
func Endpoint(ctx context.Context, value string) (Target, error) {
	if strings.HasPrefix(value, "/") {
		value = "unix://" + value
	}
	if strings.TrimSpace(value) != value || hostName.MatchString(value) && !strings.Contains(value, ".") {
		return Target{}, badServer(value)
	}
	if !strings.Contains(value, "://") {
		name, port, ok := splitPeer(value)
		if !ok {
			return Target{}, badServer(value)
		}
		value = "http://" + net.JoinHostPort(name, port)
	}
	return Resolve(ctx, value)
}
