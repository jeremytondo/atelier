package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/google/go-cmp/cmp"

	"github.com/jeremytondo/atelier/internal/testutil"
)

// Use only the public wire format here. In particular, don't share the
// CLI's client, registry types, error decoder or exit code mapping.
type peerReply struct {
	JSONRPC string
	ID      string
	Result  json.RawMessage
	Error   *struct {
		Code    int
		Message string
		Data    struct{ Code, Field string }
	}
}

func peerPOST(t *testing.T, target, method, params string) peerReply {
	t.Helper()
	return peerPOSTRevision(t, target, method, params, "8")
}

func peerPOSTRevision(t *testing.T, target, method, params string, revisions ...string) peerReply {
	t.Helper()
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":"app","method":%q,"params":%s}`, method, params)
	transport := &http.Transport{}
	if socket, ok := strings.CutPrefix(target, "unix://"); ok {
		transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "unix", socket)
		}
		target = "http://atelier"
	}
	client := http.Client{Timeout: 5 * time.Second, Transport: transport}
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, target+"/rpc", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for _, revision := range revisions {
		req.Header.Add("Atelier-API-Revision", revision)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("%s: %s: %v: %s", method, resp.Status, err, data)
	}
	var reply peerReply
	if err := json.Unmarshal(data, &reply); err != nil {
		t.Fatalf("%s: %v: %s", method, err, data)
	}
	return reply
}

func (r peerReply) valid() bool {
	return r.JSONRPC == "2.0" && r.ID == "app" && (r.Result == nil) != (r.Error == nil)
}

func compiledReplies(t *testing.T, run func(*testing.T, ...string) (string, string, int)) func(string, int, ...string) peerReply {
	t.Helper()
	return func(target string, exit int, args ...string) peerReply {
		t.Helper()
		out, stderr, code := run(t, append([]string{"-S", target, "--json"}, args...)...)
		if code != exit || (exit == 0 && stderr != "") || (exit != 0 && out != "") {
			t.Fatalf("%v: exit %d (want %d), stdout %q, stderr %q", args, code, exit, out, stderr)
		}
		var r peerReply
		if exit == 0 {
			oneLine(t, out, &r.Result)
		} else {
			oneLine(t, stderr, &r)
		}
		return r
	}
}

func checkPeerError(t *testing.T, r peerReply, number int, code, field string) {
	t.Helper()
	if r.Result != nil || r.Error == nil || r.Error.Message == "" ||
		r.Error.Code != number || r.Error.Data.Code != code || r.Error.Data.Field != field {
		t.Fatalf("want %d %s field %q, got error %+v, result %s", number, code, field, r.Error, r.Result)
	}
}

// TestFoundations follows the same peer from orientation through discovery
// and dispatch. Only the fixture provider connects to the local socket.
func TestFoundations(t *testing.T) {
	run := compiledCLI(t, filepath.Join(testutil.SocketDir(t), "unused.sock"))
	t.Setenv("HOME", t.TempDir())
	ts := tailnetServer(t, 1, "me@example.com")
	peer := "http://" + ts.Tailnet

	const windows = `{"on_desktop":true,"windows":[
		{"slot":1,"id":42,"app":"Sample","title":"Document","focused":true,"visible":true}
	]}`
	const malformed = `{"on_desktop":true,"windows":"invalid"}`
	// One read per client, then one invalid provider result per client.
	// The provider disconnects during the next read.
	serveMac(t, ts.Socket, windows, windows, malformed, malformed, "")

	cliReply := compiledReplies(t, run)
	call := func(method, params string) peerReply {
		t.Helper()
		r := peerPOST(t, peer, method, params)
		if !r.valid() {
			t.Fatalf("%s: invalid RPC reply %+v", method, r)
		}
		return r
	}
	compare := func(method, params string, args ...string) json.RawMessage {
		t.Helper()
		r := call(method, params)
		if r.Error != nil {
			t.Fatalf("%s: %+v", method, r.Error)
		}
		testutil.SameJSON(t, method, cliReply(peer, 0, args...).Result, string(r.Result))
		return r.Result
	}

	var who struct {
		Host   string
		HostID string `json:"host_id"`
		You    struct{ Admission string }
	}
	var status struct {
		HostID       string `json:"host_id"`
		InstanceID   string `json:"instance_id"`
		Revision     int    `json:"api_revision"`
		Minimum      int    `json:"api_min_revision"`
		Capabilities []string
	}
	if err := json.Unmarshal(compare("server.whoami", "{}", "whoami"), &who); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(compare("server.status", "{}", "status"), &status); err != nil {
		t.Fatal(err)
	}
	if who.Host != "ws1" || who.You.Admission != "tailscale_owner" || who.HostID == "" || who.HostID != status.HostID ||
		status.InstanceID == "" || status.Revision < 8 || status.Minimum < 1 || status.Minimum > 8 || !slices.Contains(status.Capabilities, "mac") {
		t.Fatalf("unexpected peer: %+v %+v", who, status)
	}

	type Dispatch struct {
		Name, Safety, Access, Capability string
		Transports                       []string
		Available                        bool
		Reason                           string `json:"unavailable_reason"`
	}
	type summary struct {
		Dispatch
		Summary string
	}
	var catalog struct{ Methods []summary }
	var listed []summary
	if err := json.Unmarshal(call("help.all", "{}").Result, &catalog); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(cliReply(peer, 0, "api", "list").Result, &listed); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(catalog.Methods, listed); diff != "" {
		t.Fatalf("discovery (-RPC +CLI):\n%s", diff)
	}
	const read = "mac.window.list"
	var params string
	for _, want := range []Dispatch{
		{read, "read_only", "admitted", "mac", []string{"post", "websocket"}, true, ""},
		{"provider.unregister", "mutating", "local_only", "", []string{"websocket"}, false, "local_only"},
		{"events.subscribe", "read_only", "admitted", "events", []string{"websocket"}, false, "websocket_required"},
		{"mac.window.focus", "mutating", "admitted", "mac", []string{"post", "websocket"}, true, ""},
	} {
		raw := compare("help.method", fmt.Sprintf(`{"method":%q}`, want.Name), "api", "describe", want.Name)
		var doc struct {
			summary
			Params, Result struct{ Type string }
			Examples       []struct{ Params json.RawMessage }
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		if !cmp.Equal(doc.Dispatch, want) || !slices.ContainsFunc(listed, func(m summary) bool { return cmp.Equal(m, doc.summary) }) ||
			doc.Params.Type != "object" || doc.Result.Type != "object" {
			t.Fatalf("want %+v in list and description, got %s", want, raw)
		}
		if doc.Name == read {
			if len(doc.Examples) == 0 || len(doc.Examples[0].Params) == 0 {
				t.Fatalf("%s has no example params", read)
			}
			params = string(doc.Examples[0].Params)
		}
	}

	fail := func(method, params string, number int, code, field string, exit int) {
		t.Helper()
		checkPeerError(t, call(method, params), number, code, field)
		checkPeerError(t, cliReply(peer, exit, "api", "call", method, params), number, code, field)
	}
	fail("provider.unregister", `{"namespace":"mac"}`, -32001, "refused", "", 5)
	fail("events.subscribe", `{"topics":["*"]}`, -32005, "not_supported", "", 4)
	fail("mac.window.focus", `{"slot":0}`, -32602, "bad_request", "slot", 2)
	// The provider must still be registered after the refusal. Its first
	// forwarded requests must be these reads, never the invalid focus calls.
	testutil.SameJSON(t, read, compare(read, params, "api", "call", read, params), windows)
	fail(read, params, -32603, "internal", "", 1)

	// Reconnect between clients so each loses its provider mid-call.
	checkPeerError(t, call(read, params), -32003, "unavailable", "")
	serveMac(t, ts.Socket, "")
	checkPeerError(t, cliReply(peer, 7, "api", "call", read, params), -32003, "unavailable", "")
	fail(read, params, -32601, "not_found", "", 3)

	// A plausible result for someone else's request must never reach stdout.
	var requests atomic.Int32
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		var request struct{ Method string }
		if err := json.NewDecoder(req.Body).Decode(&request); err != nil || request.Method != read {
			t.Errorf("unexpected request %q: %v", request.Method, err)
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":"wrong","result":%s}`, windows)
	}))
	defer bad.Close()
	// Check the fixture against the independent client's request ID before
	// asserting how the CLI reports the same mismatch.
	if peerPOST(t, bad.URL, read, params).valid() {
		t.Fatal("accepted a mismatched reply")
	}
	checkPeerError(t, cliReply(bad.URL, 7, "api", "call", read, params), -32003, "unavailable", "")
	if got := requests.Load(); got != 2 {
		t.Errorf("got %d requests, want one per client", got)
	}
}

// Register the app's shipped catalog. Every forwarded request must be an
// expected read. In particular, invalid focus calls must never reach the app.
// An empty result disconnects the provider instead of answering.
func registerMacFixture(t *testing.T, socket string) (context.Context, context.CancelFunc, *websocket.Conn) {
	t.Helper()
	reg, err := os.ReadFile("../../mac/Sources/AtelierKit/Provider/provider-register.json")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	local := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "unix", socket)
	}}}
	conn, _, err := websocket.Dial(ctx, "ws://atelier/ws", &websocket.DialOptions{HTTPClient: local})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"jsonrpc":"2.0","id":1,"method":"provider.register","params":`+string(reg)+`}`)); err != nil {
		t.Fatal(err)
	}
	var registered struct{ Result struct{ Registered bool } }
	if err := wsjson.Read(ctx, conn, &registered); err != nil || !registered.Result.Registered {
		t.Fatalf("provider.register: %+v %v", registered, err)
	}
	return ctx, cancel, conn
}

func serveMac(t *testing.T, socket string, results ...string) {
	t.Helper()
	ctx, cancel, conn := registerMacFixture(t, socket)
	done := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-done
	})
	go func() {
		defer close(done)
		defer conn.CloseNow()
		for _, result := range results {
			var req struct {
				ID, Params json.RawMessage
				Method     string
			}
			if err := wsjson.Read(ctx, conn, &req); err != nil {
				t.Errorf("waiting for mac.window.list: %v", err)
				return
			}
			if req.Method != "mac.window.list" || string(req.Params) != "{}" {
				t.Errorf("unexpected provider call: %s %s", req.Method, req.Params)
				return
			}
			if result == "" {
				return
			}
			if err := conn.Write(ctx, websocket.MessageText, []byte(`{"jsonrpc":"2.0","id":`+string(req.ID)+`,"result":`+result+`}`)); err != nil {
				t.Error(err)
				return
			}
		}
	}()
}
