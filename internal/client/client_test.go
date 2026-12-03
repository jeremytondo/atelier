package client

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/jeremytondo/atelier/internal/host"
	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
)

func TestResolve(t *testing.T) {
	t.Setenv("ATELIER_SOCKET", "/run/test/server.sock")
	for host, want := range map[string]string{
		"":                                 "unix:///run/test/server.sock",
		"local":                            "unix:///run/test/server.sock",
		"unix:///tmp/a/server.sock":        "unix:///tmp/a/server.sock",
		"ws1":                              "https://ws1:8443",
		"ws1.example.ts.net":               "https://ws1.example.ts.net:8443",
		"ws1:9000":                         "https://ws1:9000",
		"100.64.0.7":                       "https://100.64.0.7:8443",
		"https://ws1.example.ts.net:8443/": "https://ws1.example.ts.net:8443",
		"https://ws1:8443/atelier//":       "https://ws1:8443/atelier",
		"http://127.0.0.1:8080":            "http://127.0.0.1:8080",
		"fd7a:115c:a1e0::1":                "https://[fd7a:115c:a1e0::1]:8443",
		"[::1]":                            "https://[::1]:8443",
		"[::1]:9000":                       "https://[::1]:9000",
		"https://[::1]:8443":               "https://[::1]:8443",
	} {
		target, err := Resolve(host)
		if err != nil {
			t.Errorf("Resolve(%q): %v", host, err)
			continue
		}
		if target.Endpoint != want {
			t.Errorf("Resolve(%q) = %s, want %s", host, target.Endpoint, want)
		}
	}
	if target, _ := Resolve("local"); target.Socket != "/run/test/server.sock" {
		t.Errorf("local socket = %q", target.Socket)
	}
	for _, host := range []string{"two words", "unix://relative.sock", "ftp://ws1", "https://", "https://ws1/?x=1", "-ws1", "ws1:", "https://user@ws1", "https://:8443", "http:///rpc", "[ws1]", "[::1", "fe80::1%eth0", "[::1]:x"} {
		if _, err := Resolve(host); err == nil {
			t.Errorf("Resolve(%q) succeeded", host)
		}
	}
}

// TestTransportLeavesTimeoutsToContext checks a tailnet target's connecting
// and TLS handshake have no timeouts of their own, which would override
// --timeout.
func TestTransportLeavesTimeoutsToContext(t *testing.T) {
	target, err := Resolve("ws1")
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

func socketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "at")
	if err != nil {
		t.Fatal(err)
	}
	if len(dir) > 80 {
		if short, err := os.MkdirTemp("/tmp", "at"); err == nil {
			os.Remove(dir)
			dir = short
		}
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func startServer(t *testing.T) (*server.Server, *Client) {
	t.Helper()
	dir := socketDir(t)
	s, err := server.New(server.Config{
		SocketPath:      filepath.Join(dir, "server.sock"),
		ServeSocketPath: filepath.Join(dir, "serve.sock"),
		HostIDPath:      filepath.Join(dir, "host_id"),
		Probes: host.Probes{
			Hostname: func() (string, error) { return "ws1", nil },
			VM:       func(context.Context) bool { return false },
			OSImage:  func() (string, bool) { return "", false },
			Tailscale: func(context.Context) (tailscale.Status, error) {
				return tailscale.Status{}, errors.New("no tailscale here")
			},
			Version: func() string { return "v0.4.0" },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		s.Shutdown(ctx)
	})
	target, err := Resolve("unix://" + filepath.Join(dir, "server.sock"))
	if err != nil {
		t.Fatal(err)
	}
	c := New(target)
	t.Cleanup(c.Close)
	return s, c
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
	dir := socketDir(t)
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
			target, err := Resolve(tt.host)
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
	target, _ := Resolve("unix://" + hang)
	c := New(target)
	defer c.Close()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Call(canceled, "server.ping", nil); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled Call = %v", err)
	}
}

// TestCallOverHTTP covers a URL target, as Tailscale Serve would front, and
// an answer from something other than an Atelier server.
func TestCallOverHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

	target, err := Resolve(srv.URL)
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

	bad, _ := Resolve(srv.URL + "/elsewhere")
	c = New(bad)
	defer c.Close()
	_, err = c.Call(ctx(t), "server.ping", nil)
	if !errors.As(err, &rpcErr) || rpcErr.Data.Code != rpc.CodeUnavailable || !strings.Contains(rpcErr.Message, "HTTP 502") {
		t.Errorf("non-JSON-RPC answer = %v", err)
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
	s.Publish("op.event", "skipped")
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
	target, err := Resolve(srv.URL)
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
