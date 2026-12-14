package server

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/rpc"
)

func TestNotificationGrant(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fleet.json")
	ts := newTestServer(t, func(cfg *Config, _ *Server) {
		if cfg != nil {
			cfg.FleetPolicyPath = path
		}
	})
	vm := peer(9, "tagged-devices")
	vm.Node.Tags = []string{"tag:dev-vm"}
	ts.who.Store(&vm)
	headers := http.Header{rpc.RevisionHeader: {fmt.Sprint(APIRevision)}}
	ts.serve.http.Transport.(*http.Transport).DisableKeepAlives = false
	t.Cleanup(ts.serve.http.CloseIdleConnections)
	if code, _ := ts.serve.call(t, "help.all", nil, headers); code != 403 {
		t.Fatal(code)
	}
	if c, _, err := wsDial(t, ts.serve, headers); err == nil {
		c.CloseNow()
		t.Fatal("ungranted websocket")
	}
	if err := os.WriteFile(path, []byte(`{"vm_node_id":"nMAC","vm_tag":"tag:dev-vm","allow_notify":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	// The first denial was on a different, ungranted connection.
	ts.serve.http.CloseIdleConnections()
	if _, r := ts.serve.call(t, "mac.notify", map[string]string{"title": "x"}, headers); r.Error == nil {
		t.Fatal(r)
	}
	p := registerMac(t, ts)
	conn, _, err := wsDial(t, ts.serve, headers)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	for _, method := range []string{"mac.window.list", "mac.space.focus", "job.list", "job.get", "job.logs", "events.subscribe", "fleet.status", "fleet.call", "server.whoami", "provider.register", "host.status"} {
		if _, r := ts.serve.call(t, method, nil, headers); r.Error == nil {
			t.Fatal(method)
		}
		if r := wsCall(t, conn, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q}`, method)); r.Error == nil {
			t.Fatal(method)
		}
	}
	for _, url := range []string{"/api/help", "/llms.txt"} {
		_, body := ts.serve.do(t, http.MethodGet, url, nil, headers)
		if !strings.Contains(string(body), "mac.notify") || strings.Contains(string(body), "mac.space") || strings.Contains(string(body), "job.list") {
			t.Fatal(string(body))
		}
	}
	for _, m := range []string{"help.all", "server.status"} {
		r := wsCall(t, conn, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q}`, m))
		if r.Error != nil || strings.Contains(string(r.Result), "host_id") || strings.Contains(string(r.Result), "job.") {
			t.Fatal(string(r.Result), r.Error)
		}
	}
	if _, r := ts.serve.call(t, "mac.notify", map[string]string{"title": "x"}, http.Header{rpc.RevisionHeader: {"8"}}); r.Error == nil {
		t.Fatal("incompatible client")
	}
	done := asyncCall(ts.serve, "mac.notify", `{"title":"x"}`, headers)
	req := p.next()
	if req.Method != "mac.notify" {
		t.Fatal(req)
	}
	p.answer(req, "result", `{"delivered":true}`)
	if r := wait(t, done); string(r.Result) != `{"delivered":true}` {
		t.Fatal(r)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if code, _ := ts.serve.call(t, "help.all", nil, headers); code != 403 {
		t.Fatal(code)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	conn.Write(ctx, websocket.MessageText, []byte(`{"jsonrpc":"2.0","id":2,"method":"mac.notify","params":{"title":"after"}}`))
	if _, data, err := conn.Read(ctx); err == nil || ctx.Err() != nil {
		t.Fatalf("revoked connection: %s %v", data, err)
	}
	if len(p.reqs) != 0 {
		t.Fatal("unexpected notification")
	}
}

func TestVMManager(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fleet.json")
	if err := os.WriteFile(path, []byte(`{"vm_node_id":"nWS1","vm_tag":"tag:dev-vm","manager_node_id":"nMAC","manager_login":"me@example.com","manager_user_id":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	var changes atomic.Int32
	ts := newTestServer(t, func(cfg *Config, s *Server) {
		if cfg != nil {
			cfg.FleetPolicyPath = path
			cfg.Probes.Tailscale = func(ctx context.Context) (tailscale.Status, error) {
				st, _ := fakeProbes().Tailscale(ctx)
				st.Self.Tags = []string{"tag:dev-vm"}
				return st, nil
			}
		} else {
			rpc.Register(s.reg, rpc.Spec{Name: "fixture.change", Summary: "fixture", Safety: rpc.Mutating}, func(context.Context, struct{}) (int32, error) { return changes.Add(1), nil })
		}
	})
	for _, m := range []string{"host.status", "fixture.change"} {
		if code, r := ts.serve.call(t, m, nil, nil); code != 200 || r.Error != nil {
			t.Fatal(code, r.Error)
		}
	}
	other := peer(1, owner)
	other.Node.StableID = "nOther"
	ts.who.Store(&other)
	if code, _ := ts.serve.call(t, "fixture.change", nil, nil); code != 403 || changes.Load() != 1 {
		t.Fatal(code, changes.Load())
	}
}
