// Package client talks to an Atelier server: the one on this machine over
// server.sock, or a tailnet peer's through Tailscale Serve.
//
// Every error a Client returns for a call that didn't succeed is an
// *rpc.Error, whether the server sent it or the client couldn't reach the
// server, so callers can branch on error.data.code alone. The exception is a
// call whose context was canceled, which returns the context's error.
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
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"

	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/socket"
)

// HostEnv names the target when -H/--host isn't given.
const HostEnv = "ATELIER_HOST"

// ServePort is the port Tailscale Serve exposes serve.sock on.
const ServePort = "8443"

// maxResponse bounds a response body or WebSocket message the client reads.
const maxResponse = 64 << 20

// Target is a server to talk to.
type Target struct {
	// Endpoint names the server in messages: unix:///path for a socket, or
	// the base URL, such as https://ws1:8443.
	Endpoint string
	// Socket is the Unix socket's path, for a socket target.
	Socket string
	// base is the URL the routes hang off.
	base string
}

// hostName matches a bare tailnet host name or IPv4 address.
var hostName = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*$`)

// portNumber matches a port.
var portNumber = regexp.MustCompile(`^[0-9]{1,5}$`)

// Resolve turns a -H/--host value into a target:
//
//   - "" or "local": this machine's server.sock, at socket.DefaultPath
//     (which honors ATELIER_SOCKET)
//   - unix:///path: the socket at path
//   - a bare host name such as ws1, or an IP address (IPv6 bare or in
//     brackets), optionally with a port: https://ws1:8443, the peer's
//     serve.sock through Tailscale Serve, which terminates TLS with the name
//     MagicDNS resolves
//   - an https:// or http:// URL: that URL, as is
func Resolve(host string) (Target, error) {
	host = strings.TrimSpace(host)
	switch {
	case host == "" || host == "local":
		path, err := socket.DefaultPath()
		if err != nil {
			return Target{}, err
		}
		return socketTarget(path), nil
	case strings.HasPrefix(host, "unix://"):
		path := strings.TrimPrefix(host, "unix://")
		if !strings.HasPrefix(path, "/") {
			return Target{}, fmt.Errorf("host %q: a unix:// target needs an absolute path, as in unix:///run/user/1000/atelier/server.sock", host)
		}
		return socketTarget(path), nil
	case strings.Contains(host, "://"):
		u, err := url.Parse(host)
		if err != nil {
			return Target{}, fmt.Errorf("host %q: %v", host, err)
		}
		if u.Scheme != "https" && u.Scheme != "http" || u.Hostname() == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
			return Target{}, fmt.Errorf("host %q: use local, unix:///path, a tailnet host name such as ws1, or an https:// URL", host)
		}
		base := strings.TrimRight(u.String(), "/")
		return Target{Endpoint: base, base: base}, nil
	default:
		hostPort, ok := peerHostPort(host)
		if !ok {
			return Target{}, fmt.Errorf("host %q: use local, unix:///path, a tailnet host name such as ws1, or an https:// URL", host)
		}
		base := "https://" + hostPort
		return Target{Endpoint: base, base: base}, nil
	}
}

// peerHostPort checks a host name or IP address, with an optional port, and
// returns it as host:port, adding ServePort when there's no port.
func peerHostPort(host string) (string, bool) {
	name, port, err := net.SplitHostPort(host)
	if err != nil {
		// No port: ws1, 100.64.0.1, fd7a:115c:a1e0::1 or [fd7a:115c:a1e0::1].
		name, port = host, ServePort
		if strings.HasPrefix(host, "[") {
			if !strings.HasSuffix(host, "]") {
				return "", false
			}
			name = host[1 : len(host)-1]
		}
	}
	if !portNumber.MatchString(port) {
		return "", false
	}
	addr, err := netip.ParseAddr(name)
	switch {
	case err == nil && addr.Zone() == "":
	case err != nil && hostName.MatchString(name) && !strings.HasPrefix(host, "["):
	default:
		return "", false
	}
	return net.JoinHostPort(name, port), true
}

func socketTarget(path string) Target {
	return Target{Endpoint: "unix://" + path, Socket: path, base: "http://atelier"}
}

// Client calls one server's API.
type Client struct {
	target Target
	http   *http.Client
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
		// and TLS handshake timeouts, which would override --timeout.
		transport = http.DefaultTransport.(*http.Transport).Clone()
		transport.DialContext = new(net.Dialer).DialContext
		transport.TLSHandshakeTimeout = 0
	}
	return &Client{target: target, http: &http.Client{Transport: transport}}
}

// Target is the server the client calls.
func (c *Client) Target() Target { return c.target }

// Close releases the client's idle connections.
func (c *Client) Close() { c.http.CloseIdleConnections() }

// Call calls method over POST /rpc with params, a JSON object or empty for
// {}, and returns its result.
func (c *Client) Call(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, error) {
	if len(bytes.TrimSpace(params)) == 0 {
		params = json.RawMessage("{}")
	}
	body, err := json.Marshal(rpc.Request{JSONRPC: "2.0", ID: c.id(), Method: method, Params: params})
	if err != nil {
		return nil, rpc.Errorf(rpc.CodeBadRequest, "encoding the request: %v", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.target.base+"/rpc", bytes.NewReader(body))
	if err != nil {
		return nil, rpc.Errorf(rpc.CodeBadRequest, "%v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, c.unreachable(ctx, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil {
		return nil, c.unreachable(ctx, err)
	}
	r, ok := decodeResponse(data)
	if !ok {
		return nil, c.notRPC(resp.StatusCode, data)
	}
	if r.Error != nil {
		return nil, r.Error
	}
	return r.Result, nil
}

func (c *Client) id() json.RawMessage {
	return json.RawMessage(fmt.Sprint(c.nextID.Add(1)))
}

// decodeResponse decodes a JSON-RPC response, reporting false if data isn't
// one. It's lenient about fields it doesn't know, so newer servers work.
func decodeResponse(data []byte) (rpc.Response, bool) {
	var r rpc.Response
	if err := json.Unmarshal(data, &r); err != nil || r.JSONRPC != "2.0" || (r.Error == nil && r.Result == nil) {
		return rpc.Response{}, false
	}
	return r, true
}

// notRPC is the error for an answer that isn't a JSON-RPC response, such as
// Tailscale Serve's when nothing listens on the peer's serve.sock.
func (c *Client) notRPC(status int, data []byte) error {
	snippet := strings.Join(strings.Fields(string(data)), " ")
	if len(snippet) > 200 {
		snippet = snippet[:200] + "…"
	}
	if snippet == "" {
		snippet = "an empty body"
	}
	return rpc.Errorf(rpc.CodeUnavailable, "%s answered HTTP %d with something other than a JSON-RPC response (is an Atelier server running there?): %s", c.target.Endpoint, status, snippet)
}

// unreachable turns a failure to reach the server into an *rpc.Error:
// timeout if ctx's deadline passed, unavailable otherwise. A canceled ctx
// returns its error as is.
func (c *Client) unreachable(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	var netErr net.Error
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) || errors.As(err, &netErr) && netErr.Timeout() {
		return rpc.Errorf(rpc.CodeTimeout, "%s didn't answer in time", c.target.Endpoint)
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	msg := fmt.Sprintf("can't reach the Atelier server at %s: %v", c.target.Endpoint, err)
	if c.target.Socket != "" && (errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED)) {
		msg += "; is it running? Start it with `atelier server run`"
	}
	return rpc.NewError(rpc.CodeUnavailable, msg)
}
