package client

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
)

// fakeStatus is a tailnet with this machine, ws1, and a peer, mac.
func fakeStatus(context.Context) (tailscale.Status, error) {
	return tailscale.Status{
		BackendState:   "Running",
		MagicDNSSuffix: "example.ts.net",
		Self:           &tailscale.Node{DNSName: "ws1.example.ts.net.", TailscaleIPs: []string{"100.64.0.1"}},
		Peer: map[string]*tailscale.Node{
			"nodekey:2": {DNSName: "mac.example.ts.net.", TailscaleIPs: []string{"100.64.0.7", "fd7a:115c:a1e0::7"}},
		},
	}, nil
}

func TestResolve(t *testing.T) {
	t.Setenv("ATELIER_SOCKET", "/run/test/server.sock")
	for host, want := range map[string]string{
		"":                                 "unix:///run/test/server.sock",
		"local":                            "unix:///run/test/server.sock",
		"unix:///tmp/a/server.sock":        "unix:///tmp/a/server.sock",
		"ws1":                              "http://ws1.example.ts.net:8443",
		"mac:9000":                         "http://mac.example.ts.net:9000",
		"ws1.example.ts.net":               "http://ws1.example.ts.net:8443",
		"ws1.other.ts.net:9000":            "http://ws1.other.ts.net:9000",
		"100.64.0.7":                       "http://100.64.0.7:8443",
		"100.64.0.1:9000":                  "http://100.64.0.1:9000",
		"fd7a:115c:a1e0::7":                "http://[fd7a:115c:a1e0::7]:8443",
		"[fd7a:115c:a1e0::7]:9000":         "http://[fd7a:115c:a1e0::7]:9000",
		"https://ws1.example.ts.net:8443/": "https://ws1.example.ts.net:8443",
		"https://ws1:8443/atelier//":       "https://ws1:8443/atelier",
		"http://127.0.0.1:8080":            "http://127.0.0.1:8080",
		"https://[::1]:8443":               "https://[::1]:8443",
	} {
		target, err := resolve(context.Background(), host, fakeStatus)
		if err != nil {
			t.Errorf("Resolve(%q): %v", host, err)
			continue
		}
		if target.Endpoint != want {
			t.Errorf("Resolve(%q) = %s, want %s", host, target.Endpoint, want)
		}
	}
	if target, _ := Resolve(context.Background(), "local"); target.Socket != "/run/test/server.sock" {
		t.Errorf("local socket = %q", target.Socket)
	}

	noTailscale := func(context.Context) (tailscale.Status, error) {
		return tailscale.Status{}, errors.New("tailscale isn't installed")
	}
	noMagicDNS := func(ctx context.Context) (tailscale.Status, error) {
		st, err := fakeStatus(ctx)
		st.MagicDNSSuffix = ""
		return st, err
	}
	stopped := func(ctx context.Context) (tailscale.Status, error) {
		st, err := fakeStatus(ctx)
		st.BackendState = "Stopped"
		return st, err
	}
	for _, tt := range []struct {
		host   string
		status func(context.Context) (tailscale.Status, error)
		code   rpc.ErrorCode
		msg    string
	}{
		{"ws1", noTailscale, rpc.CodeUnavailable, "pass the full name, such as ws1.<tailnet>.ts.net"},
		{"ws1", noMagicDNS, rpc.CodeUnavailable, "pass the full name, such as ws1.<tailnet>.ts.net"},
		{"ws1", stopped, rpc.CodeUnavailable, "Tailscale isn't running here"},
	} {
		_, err := resolve(context.Background(), tt.host, tt.status)
		var rpcErr *rpc.Error
		if !errors.As(err, &rpcErr) || rpcErr.Data.Code != tt.code || !strings.Contains(rpcErr.Message, tt.msg) {
			t.Errorf("Resolve(%q) = %v, want %s mentioning %q", tt.host, err, tt.code, tt.msg)
		}
	}

	for _, host := range []string{"two words", "unix://relative.sock", "ftp://ws1", "https://", "https://ws1/?x=1", "-ws1", "ws1:", "https://user@ws1", "https://:8443", "http:///rpc", "[ws1]", "[::1", "fe80::1%eth0", "[::1]:x"} {
		_, err := resolve(context.Background(), host, fakeStatus)
		var rpcErr *rpc.Error
		if !errors.As(err, &rpcErr) || rpcErr.Data.Code != rpc.CodeBadRequest {
			t.Errorf("Resolve(%q) = %v, want bad_request", host, err)
		}
	}
}

func TestIsLocal(t *testing.T) {
	for host, want := range map[string]bool{
		"":                          true,
		"  ":                        true,
		"local":                     true,
		" local\n":                  true,
		"Local":                     false,
		"ws1":                       false,
		"localhost":                 false,
		"unix:///tmp/a/server.sock": false,
		"http://127.0.0.1:8080":     false,
	} {
		if got := IsLocal(host); got != want {
			t.Errorf("IsLocal(%q) = %v, want %v", host, got, want)
		}
	}
}

// TestNewIgnoresProxy reaches a tailnet peer directly, never through
// $HTTP_PROXY, which would see its plain-HTTP calls.
func TestNewIgnoresProxy(t *testing.T) {
	c := New(Target{Endpoint: "http://ws1.example.ts.net:8443", base: "http://ws1.example.ts.net:8443"})
	if proxy := c.http.Transport.(*http.Transport).Proxy; proxy != nil {
		t.Error("the client's transport uses a proxy")
	}
}

func TestResolveWithoutRuntimeDir(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("macOS doesn't use XDG_RUNTIME_DIR")
	}
	t.Setenv("ATELIER_SOCKET", "")
	t.Setenv("XDG_RUNTIME_DIR", "")
	_, err := Resolve(context.Background(), "local")
	var rpcErr *rpc.Error
	if !errors.As(err, &rpcErr) || rpcErr.Data.Code != rpc.CodeUnavailable || !strings.Contains(rpcErr.Message, "ATELIER_SOCKET") {
		t.Errorf("Resolve(local) = %v, want unavailable naming ATELIER_SOCKET", err)
	}
}

// TestTransportLeavesTimeoutsToContext checks a tailnet target's connecting
// and TLS handshake have no timeouts of their own, which would override
// --timeout.
func TestTransportLeavesTimeoutsToContext(t *testing.T) {
	target, err := Resolve(context.Background(), "ws1.example.ts.net")
	if err != nil {
		t.Fatal(err)
	}
	transport := New(target).http.Transport.(*http.Transport)
	if transport.TLSHandshakeTimeout != 0 {
		t.Errorf("TLSHandshakeTimeout = %v, want none", transport.TLSHandshakeTimeout)
	}
	// A dial with no deadline of its own waits as long as ctx allows.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	conn, err := transport.DialContext(ctx(t), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
}

func startServer(t *testing.T) (*testserver.Server, *Client) {
	t.Helper()
	ts := testserver.Start(t)
	target, err := Resolve(context.Background(), "unix://"+ts.Socket)
	if err != nil {
		t.Fatal(err)
	}
	c := New(target)
	t.Cleanup(c.Close)
	return ts, c
}

func ctx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestCall(t *testing.T) {
	_, c := startServer(t)
	result, err := c.Call(ctx(t), "server.whoami", nil)
	if err != nil {
		t.Fatal(err)
	}
	var w server.Whoami
	if err := json.Unmarshal(result, &w); err != nil || w.Host != "ws1" {
		t.Errorf("server.whoami = %s (%v)", result, err)
	}

	_, err = c.Call(ctx(t), "help.method", json.RawMessage(`{"name": "x"}`))
	var rpcErr *rpc.Error
	if !errors.As(err, &rpcErr) || rpcErr.Code != -32602 || rpcErr.Data.Code != rpc.CodeBadRequest || rpcErr.Data.Field != "name" {
		t.Errorf("unknown field: %#v", err)
	}
}

func TestCallUnreachable(t *testing.T) {
	dir := testutil.SocketDir(t)
	hang := filepath.Join(dir, "hang.sock")
	ln, err := net.Listen("unix", hang)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	for name, tt := range map[string]struct {
		host string
		code rpc.ErrorCode
	}{
		"missing socket": {"unix://" + filepath.Join(dir, "none.sock"), rpc.CodeUnavailable},
		"never answers":  {"unix://" + hang, rpc.CodeTimeout},
	} {
		t.Run(name, func(t *testing.T) {
			target, err := Resolve(context.Background(), tt.host)
			if err != nil {
				t.Fatal(err)
			}
			c := New(target)
			defer c.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			start := time.Now()
			_, err = c.Call(ctx, "server.ping", nil)
			var rpcErr *rpc.Error
			if !errors.As(err, &rpcErr) || rpcErr.Data.Code != tt.code {
				t.Errorf("Call = %v, want %s", err, tt.code)
			} else if name == "missing socket" && strings.Contains(rpcErr.Message, "may have") {
				t.Errorf("nothing was sent: %v", err)
			}
			if elapsed := time.Since(start); elapsed > 2*time.Second {
				t.Errorf("took %v", elapsed)
			}
			if _, err := c.Subscribe(ctx, []string{"*"}); !errors.As(err, &rpcErr) || rpcErr.Data.Code != tt.code {
				t.Errorf("Subscribe = %v, want %s", err, tt.code)
			}
		})
	}

	// A canceled call reports the cancellation, not an error code.
	target, _ := Resolve(context.Background(), "unix://"+hang)
	c := New(target)
	defer c.Close()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Call(canceled, "server.ping", nil); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled Call = %v", err)
	}
}

// TestCallOverTailnet calls a peer's tailnet listener by its address, as
// -S 100.64.0.2 does, and is admitted as the tailnet owner.
func TestCallOverTailnet(t *testing.T) {
	const owner = "me@example.com"
	ts := testserver.StartWith(t, testserver.Options{
		Tailscale: func(context.Context) (tailscale.Status, error) {
			return tailscale.Status{
				BackendState: "Running",
				Self:         &tailscale.Node{ID: "nWS1", TailscaleIPs: []string{"100.64.0.1"}, UserID: 1},
				User:         map[string]tailscale.UserProfile{"1": {ID: 1, LoginName: owner}},
			}, nil
		},
		WhoIs: func(context.Context, netip.Addr) (tailscale.WhoIs, error) {
			return tailscale.WhoIs{
				Node:        &tailscale.WhoIsNode{StableID: "nMAC", Name: "mac.example.ts.net.", User: 1},
				UserProfile: &tailscale.UserProfile{ID: 1, LoginName: owner},
			}, nil
		},
	})
	target, err := Resolve(context.Background(), ts.Tailnet)
	if err != nil {
		t.Fatal(err)
	}
	if target.Endpoint != "http://"+ts.Tailnet {
		t.Errorf("endpoint = %s, want http://%s", target.Endpoint, ts.Tailnet)
	}
	c := New(target)
	defer c.Close()
	result, err := c.Call(ctx(t), "server.whoami", nil)
	var w server.Whoami
	if err == nil {
		err = json.Unmarshal(result, &w)
	}
	if want := (server.Caller{Transport: "tailnet", Admission: server.TailscaleOwner, Login: owner, Node: "mac.example.ts.net"}); err != nil || w.You != want {
		t.Errorf("server.whoami = %s, %v; want you = %+v", result, err, want)
	}
}

// TestCallOverHTTP covers a URL target, and an answer from something other
// than an Atelier server.
func TestCallOverHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/moved/rpc" {
			http.Redirect(w, r, "/rpc", http.StatusTemporaryRedirect)
			return
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", ct)
		}
		if r.URL.Path != "/rpc" || r.Method != http.MethodPost {
			http.Error(w, "Bad Gateway", http.StatusBadGateway)
			return
		}
		var req rpc.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if string(req.Params) != "{}" {
			t.Errorf("params = %s, want {}", req.Params)
		}
		switch req.Method {
		case "server.ping":
			json.NewEncoder(w).Encode(rpc.Response{JSONRPC: "2.0", ID: req.ID, Result: json.RawMessage(`{"pong":true}`)})
		default:
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(rpc.Response{JSONRPC: "2.0", ID: req.ID, Error: rpc.NewError(rpc.CodeRefused, "no")})
		}
	}))
	defer srv.Close()

	target, err := Resolve(context.Background(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	c := New(target)
	defer c.Close()
	if result, err := c.Call(ctx(t), "server.ping", nil); err != nil || string(result) != `{"pong":true}` {
		t.Errorf("server.ping = %s, %v", result, err)
	}
	var rpcErr *rpc.Error
	if _, err := c.Call(ctx(t), "server.whoami", nil); !errors.As(err, &rpcErr) || rpcErr.Data.Code != rpc.CodeRefused {
		t.Errorf("refused call = %v", err)
	}

	bad, _ := Resolve(context.Background(), srv.URL+"/elsewhere")
	c = New(bad)
	defer c.Close()
	_, err = c.Call(ctx(t), "server.ping", nil)
	if !errors.As(err, &rpcErr) || rpcErr.Data.Code != rpc.CodeUnavailable || !strings.Contains(rpcErr.Message, "HTTP 502") {
		t.Errorf("non-JSON-RPC answer = %v", err)
	}

	// A redirect is reported, never followed.
	moved, _ := Resolve(context.Background(), srv.URL+"/moved")
	c = New(moved)
	defer c.Close()
	_, err = c.Call(ctx(t), "server.ping", nil)
	if !errors.As(err, &rpcErr) || rpcErr.Data.Code != rpc.CodeUnavailable || !strings.Contains(rpcErr.Message, "HTTP 307") {
		t.Errorf("redirected call = %v, want unavailable for HTTP 307", err)
	}
}

func TestSubscribe(t *testing.T) {
	s, c := startServer(t)
	stream, err := c.Subscribe(ctx(t), []string{"host.*"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(stream.SubscriptionID, "sub_") {
		t.Errorf("subscription ID = %q", stream.SubscriptionID)
	}
	// The subscription is live once Subscribe returns.
	s.Publish("job.event", "skipped")
	s.Publish("host.changed", map[string]int{"n": 1})
	ev, err := stream.Next(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	if ev.Topic != "host.changed" || ev.Seq != 1 || ev.SubscriptionID != stream.SubscriptionID || string(ev.Data) != `{"n":1}` {
		t.Errorf("event = %+v", ev)
	}

	// The server shutting down ends the stream as unavailable.
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go s.Shutdown(shutdown)
	_, err = stream.Next(ctx(t))
	var rpcErr *rpc.Error
	if !errors.As(err, &rpcErr) || rpcErr.Data.Code != rpc.CodeUnavailable {
		t.Errorf("Next after shutdown = %v, want unavailable", err)
	}
	stream.Close()
}

func TestSubscribeErrors(t *testing.T) {
	_, c := startServer(t)
	_, err := c.Subscribe(ctx(t), []string{"Bad Topic"})
	var rpcErr *rpc.Error
	if !errors.As(err, &rpcErr) || rpcErr.Data.Code != rpc.CodeBadRequest || rpcErr.Data.Field != "topics[0]" {
		t.Errorf("bad topic = %v", err)
	}

	// Ending the context ends the stream with its error.
	stream, err := c.Subscribe(ctx(t), []string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	done, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := stream.Next(done); !errors.Is(err, context.Canceled) {
		t.Errorf("Next with a canceled context = %v", err)
	}
	if _, err := stream.Next(ctx(t)); err == nil || errors.Is(err, io.EOF) {
		t.Errorf("Next after the stream ended = %v", err)
	}
}

// TestSubscribeClosedBeforeReply checks a server that closes the WebSocket,
// even normally, before answering events.subscribe is unavailable, not EOF.
func TestSubscribeClosedBeforeReply(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		conn.Close(websocket.StatusNormalClosure, "")
	}))
	defer srv.Close()
	target, err := Resolve(context.Background(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	c := New(target)
	defer c.Close()
	_, err = c.Subscribe(ctx(t), []string{"*"})
	var rpcErr *rpc.Error
	if !errors.As(err, &rpcErr) || rpcErr.Data.Code != rpc.CodeUnavailable {
		t.Errorf("Subscribe = %v, want unavailable", err)
	}
}

func TestRetryableConnectionErrors(t *testing.T) {
	var link *ConnectionError
	for cause, want := range map[error]bool{
		syscall.EHOSTDOWN: true, syscall.ENETDOWN: true, syscall.ENETRESET: true,
		&net.DNSError{IsTemporary: true}: true, &net.DNSError{IsTimeout: true}: true,
		&net.DNSError{IsNotFound: true}: false, syscall.EPERM: false,
	} {
		err := connectionFailure(&net.OpError{Op: "dial", Err: cause}, rpc.NewError(rpc.CodeUnavailable, "down"))
		if errors.As(err, &link) != want {
			t.Errorf("%v: %T", cause, err)
		}
	}
	s := new(Stream)
	for reason, want := range map[string]bool{rpc.SlowConsumerReason: true, "policy denied": false} {
		if err := s.ended(websocket.CloseError{Code: websocket.StatusPolicyViolation, Reason: reason}); errors.As(err, &link) != want {
			t.Errorf("%s: %T", reason, err)
		}
	}
}

func TestEndpointRequiresAddress(t *testing.T) {
	for _, v := range []string{"mini", "local", "localhost"} {
		if _, err := Endpoint(t.Context(), v); err == nil || !strings.Contains(err.Error(), "--host") || rpc.AsError(err).Data.Code != rpc.CodeBadRequest {
			t.Errorf("%q: %v", v, err)
		}
	}
	for _, v := range []string{"/tmp/private.sock", "unix:///tmp/private.sock", "100.64.0.2", "::1", "mini.example", "mini:8443", "http://mini"} {
		if _, err := Endpoint(t.Context(), v); err != nil {
			t.Errorf("%q: %v", v, err)
		}
	}
}

func TestRevision10Transfer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(rpc.RevisionHeader) != "10" || r.Header.Get(rpc.HostHeader) != "mac" || r.Header.Get(rpc.NodeHeader) != "node" {
			t.Errorf("missing revision 10 or identity constraints on %s", r.URL.Path)
			http.Error(w, "rejected", 403)
			return
		}
		if r.URL.Path == "/transfer" {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			conn.CloseNow()
			return
		}
		var q rpc.Request
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil || q.Method != "transfer.start" {
			t.Errorf("unexpected call %s: %v", q.Method, err)
		}
		json.NewEncoder(w).Encode(rpc.Response{JSONRPC: "2.0", ID: q.ID, Result: json.RawMessage("{}")})
	}))
	defer srv.Close()
	target, err := Resolve(t.Context(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	target.NodeID = "node"
	c := New(target).ForHost("mac")
	defer c.Close()
	if _, err := c.Call(t.Context(), "transfer.start", nil); err != nil {
		t.Fatal(err)
	}
	conn, err := c.Transfer(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	conn.CloseNow()
}
