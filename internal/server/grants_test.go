package server

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	atelier "github.com/jeremytondo/atelier/internal/client"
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
	if _, r := ts.serve.call(t, "mac.notify", map[string]string{"title": "x"}, headers); r.Error == nil {
		t.Fatal(r)
	}
	// Notification access must not allow confirmation of a hidden host ID.
	for _, id := range []string{ts.HostID(), "other"} {
		pinned := headers.Clone()
		pinned.Set(rpc.HostHeader, id)
		if code, _ := ts.serve.call(t, "server.status", nil, pinned); code != http.StatusForbidden {
			t.Fatalf("notification-only host constraint returned %d", code)
		}
	}
	p := registerMac(t, ts)
	conn, _, err := wsDial(t, ts.serve, headers)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	for _, method := range []string{"mac.window.list", "mac.space.focus", "job.list", "job.get", "job.logs", "events.subscribe", "host.list", "host.call", "server.whoami", "provider.register", "host.status"} {
		if _, r := ts.serve.call(t, method, nil, headers); r.Error == nil {
			t.Fatal(method)
		}
		if r := wsCall(t, conn, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q}`, method)); r.Error == nil {
			t.Fatal(method)
		}
	}
	if res, _ := ts.serve.do(t, http.MethodGet, "/healthz", nil, headers); res.StatusCode != 403 {
		t.Fatalf("VM can probe unrelated route: %d", res.StatusCode)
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
	// Keep the HTTP connection but withdraw the authenticated tag.
	other := peer(9, "tagged-devices")
	other.Node.Tags = []string{"tag:other"}
	ts.who.Store(&other)
	if code, _ := ts.serve.call(t, "help.all", nil, headers); code != 403 {
		t.Fatalf("retagged VM still admitted over HTTP: %d", code)
	}
	ts.who.Store(&vm)
	if code, _ := ts.serve.call(t, "help.all", nil, headers); code != 200 {
		t.Fatal(code)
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

func TestNotificationGrantRespectsLocalProvider(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fleet.json")
	if err := os.WriteFile(path, []byte(`{"vm_node_id":"nMAC","vm_tag":"tag:dev-vm","allow_notify":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	ts := newTestServer(t, func(cfg *Config, _ *Server) {
		if cfg != nil {
			cfg.FleetPolicyPath = path
		}
	})
	vm := peer(9, "tagged-devices")
	vm.Node.Tags = []string{"tag:dev-vm"}
	ts.who.Store(&vm)
	p := dialProvider(t, ts.socket, nil)
	if r := p.register(strings.Replace(macParams, `"access":"admitted"`, `"access":"local_only"`, 1)); r.Error != nil {
		t.Fatal(r.Error)
	}
	headers := http.Header{rpc.RevisionHeader: {fmt.Sprint(APIRevision)}}
	if code, r := ts.serve.call(t, "help.all", nil, headers); code != 200 || r.Error != nil || strings.Contains(string(r.Result), "mac.notify") {
		t.Fatalf("local-only notification discovery: %d %+v", code, r)
	}
	if _, r := ts.serve.call(t, "mac.notify", map[string]string{"title": "x"}, headers); r.Error == nil || len(p.reqs) != 0 {
		t.Fatalf("forwarded local-only call: %+v", r)
	}
}

func TestNotificationRevokedDuringDelivery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fleet.json")
	if err := os.WriteFile(path, []byte(`{"vm_node_id":"nMAC","vm_tag":"tag:dev-vm","allow_notify":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	ts := newTestServer(t, func(cfg *Config, _ *Server) {
		if cfg != nil {
			cfg.FleetPolicyPath = path
		}
	})
	vm := peer(9, "tagged-devices")
	vm.Node.Tags = []string{"tag:dev-vm"}
	ts.who.Store(&vm)
	p := registerMac(t, ts)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	target, err := atelier.Resolve(ctx, "http://"+ts.serve.addr)
	if err != nil {
		t.Fatal(err)
	}
	c := atelier.New(target)
	defer c.Close()
	done := make(chan error, 1)
	go func() {
		_, err := c.Call(ctx, "mac.notify", []byte(`{"title":"sent"}`))
		done <- err
	}()
	req := p.next()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	p.answer(req, "result", `{"delivered":true}`)
	var lost *atelier.LostReply
	if err := <-done; !errors.As(err, &lost) || ctx.Err() != nil {
		t.Fatalf("dispatched notification: %v", err)
	}
	if _, err := c.Call(ctx, "mac.notify", []byte(`{"title":"denied"}`)); err == nil || errors.As(err, &lost) || rpc.AsError(err).Data.Code != rpc.CodeRefused || len(p.reqs) != 0 {
		t.Fatalf("before dispatch: %v", err)
	}
}

func TestPolicyFileAndIdentity(t *testing.T) {
	const good = `{"vm_node_id":"nMAC","vm_tag":"tag:dev","allow_notify":true}`
	dir := t.TempDir()
	path := filepath.Join(dir, "fleet.json")
	ts := newTestServer(t, func(cfg *Config, _ *Server) {
		if cfg != nil {
			cfg.FleetPolicyPath = path
		}
	})
	for _, tc := range []struct {
		name, data string
		mode       os.FileMode
		allow      bool
	}{
		{"readable", good, 0644, true},
		{"group write", good, 0660, false},
		{"other write", good, 0602, false},
		{"link", good, 0600, false},
		{"oversize", good + strings.Repeat(" ", 65536), 0600, false},
		{"duplicate", strings.Replace(good, `"allow_notify"`, `"allow_notify":false,"allow_notify"`, 1), 0600, false},
		{"unknown", strings.Replace(good, "}", `,"other":true}`, 1), 0600, false},
		{"broken", good + "{", 0600, false},
		{"multi-tag", good, 0600, false},
		{"shared", good, 0600, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer os.Remove(path)
			file := path
			if tc.name == "link" {
				file = filepath.Join(dir, "target")
				if err := os.Symlink(file, path); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(file, []byte(tc.data), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(file, tc.mode); err != nil {
				t.Fatal(err)
			}
			vm := peer(9, "tagged-devices")
			vm.Node.Tags = []string{"tag:dev"}
			if tc.name == "multi-tag" {
				vm.Node.Tags = append(vm.Node.Tags, "tag:unrelated")
			}
			if tc.name == "shared" {
				vm.Node.Sharer = 2
			}
			ts.who.Store(&vm)
			if code, _ := ts.serve.call(t, "help.all", nil, nil); (code == 200) != tc.allow {
				t.Errorf("grant: %d", code)
			}
			ts.who.Store(new(peer(1, owner)))
			if code, _ := ts.serve.call(t, "server.ping", nil, nil); code != 200 {
				t.Errorf("personal peer: %d", code)
			}
		})
	}
}

func TestManagerGrantRechecks(t *testing.T) {
	for _, withdraw := range []string{"file", "tag", "caller"} {
		t.Run(withdraw, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "fleet.json")
			if err := os.WriteFile(path, []byte(`{"vm_node_id":"nWS1","vm_tag":"tag:dev","manager_node_id":"nMAC","manager_login":"me@example.com","manager_user_id":1}`), 0600); err != nil {
				t.Fatal(err)
			}
			var changed atomic.Bool
			ts := newTestServer(t, func(cfg *Config, _ *Server) {
				if cfg != nil {
					cfg.FleetPolicyPath = path
					cfg.Probes.Tailscale = func(ctx context.Context) (tailscale.Status, error) {
						st, _ := fakeProbes().Tailscale(ctx)
						st.Self.Tags = []string{"tag:dev"}
						if changed.Load() {
							st.Self.Tags = []string{"tag:other"}
						}
						return st, nil
					}
				}
			})
			ts.serve.http.Transport.(*http.Transport).DisableKeepAlives = false
			t.Cleanup(ts.serve.http.CloseIdleConnections)
			conn, _, err := wsDial(t, ts.serve, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.CloseNow()
			if code, _ := ts.serve.call(t, "server.ping", nil, nil); code != 200 {
				t.Fatal(code)
			}
			for range cap(ts.identifying) {
				ts.identifying <- struct{}{}
			}
			if code, _ := ts.serve.call(t, "server.ping", nil, nil); code != 503 {
				t.Errorf("pressure: %d", code)
			}
			if r := wsCall(t, conn, `{"jsonrpc":"2.0","id":1,"method":"server.ping"}`); r.Error == nil || r.Error.Data.Code != rpc.CodeUnavailable {
				t.Fatal(r)
			}
			for range cap(ts.identifying) {
				<-ts.identifying
			}
			if code, _ := ts.serve.call(t, "server.ping", nil, nil); code != 200 {
				t.Fatal(code)
			}
			if r := wsCall(t, conn, `{"jsonrpc":"2.0","id":2,"method":"events.subscribe","params":{"topics":["test.*"]}}`); r.Error != nil {
				t.Fatal(r.Error)
			}
			switch withdraw {
			case "file":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			case "tag":
				changed.Store(true)
			case "caller":
				other := peer(1, owner)
				other.Node.StableID = "other"
				ts.who.Store(&other)
			}
			if err := ts.Publish("test.private", map[string]string{"value": "private"}); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			if _, data, err := conn.Read(ctx); err == nil || ctx.Err() != nil {
				t.Fatalf("withdrawn subscription: %s %v", data, err)
			}
			if code, _ := ts.serve.call(t, "job.list", nil, nil); code != 403 {
				t.Fatalf("withdrawn HTTP: %d", code)
			}
		})
	}
}

func TestManagerRetaggedWhileReadingRequest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fleet.json")
	if err := os.WriteFile(path, []byte(`{"vm_node_id":"nWS1","vm_tag":"tag:dev","manager_node_id":"nMAC","manager_login":"me@example.com","manager_user_id":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	var sends atomic.Int32
	ts := newTestServer(t, func(cfg *Config, s *Server) {
		if cfg != nil {
			cfg.FleetPolicyPath = path
			cfg.Probes.Tailscale = func(ctx context.Context) (tailscale.Status, error) {
				st, _ := fakeProbes().Tailscale(ctx)
				st.Self.Tags = []string{"tag:dev"}
				return st, nil
			}
			return
		}
		rpc.Register(s.reg, rpc.Spec{Name: "fixture.change", Summary: "fixture", Safety: rpc.Mutating}, func(context.Context, struct{}) (int32, error) { return sends.Add(1), nil })
	})
	conn, err := net.DialTimeout("tcp", ts.serve.addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(3 * time.Second))
	body := `{"jsonrpc":"2.0","id":1,"method":"fixture.change"}`
	fmt.Fprintf(conn, "POST /rpc HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\nExpect: 100-continue\r\n\r\n", ts.serve.addr, len(body))
	reader := bufio.NewReader(conn)
	first, err := http.ReadResponse(reader, nil)
	if err != nil || first.StatusCode != 100 {
		t.Fatal(first, err)
	}
	first.Body.Close()
	other := peer(1, owner)
	other.Node.Tags = []string{"tag:other"}
	ts.who.Store(&other)
	fmt.Fprint(conn, body)
	response, err := http.ReadResponse(reader, nil)
	if err != nil || response.StatusCode != 403 || sends.Load() != 0 {
		t.Fatalf("response %v err %v changes %d", response, err, sends.Load())
	}
	response.Body.Close()
}
