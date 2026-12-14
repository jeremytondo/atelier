package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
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

// Every transition is admissible on a new connection. An existing connection
// must never inherit a new identity or a different grant.
func TestOwnerSessionTransitions(t *testing.T) {
	for _, change := range []string{"caller_tag", "receiver_tag", "caller_node", "receiver_node", "owner_id", "owner_login"} {
		t.Run(change, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "fleet.json")
			policy := `{"vm_node_id":"nMAC","vm_tag":"tag:dev","allow_notify":true}`
			if change == "receiver_tag" {
				policy = `{"vm_node_id":"nWS1","vm_tag":"tag:dev","manager_node_id":"nMAC","manager_login":"me@example.com","manager_user_id":1}`
			}
			if err := os.WriteFile(path, []byte(policy), 0600); err != nil {
				t.Fatal(err)
			}
			var changed atomic.Bool
			var writes atomic.Int32
			ts := newTestServer(t, func(cfg *Config, s *Server) {
				if cfg == nil {
					rpc.Register(s.reg, rpc.Spec{Name: "fixture.change", Summary: "fixture", Safety: rpc.Mutating}, func(context.Context, struct{}) (int32, error) { return writes.Add(1), nil })
					return
				}
				cfg.FleetPolicyPath = path
				cfg.Probes.Tailscale = func(ctx context.Context) (tailscale.Status, error) {
					st, _ := fakeProbes().Tailscale(ctx)
					if changed.Load() {
						switch change {
						case "receiver_tag":
							st.Self.Tags = []string{"tag:dev"}
						case "receiver_node":
							st.Self.ID = "replacement"
						case "owner_id":
							st.Self.UserID = 2
							st.User["2"] = tailscale.UserProfile{ID: 2, LoginName: owner}
						case "owner_login":
							st.User["1"] = tailscale.UserProfile{ID: 1, LoginName: "new@example.com"}
						}
					}
					return st, nil
				}
			})
			ts.serve.http.Transport.(*http.Transport).DisableKeepAlives = false
			t.Cleanup(ts.serve.http.CloseIdleConnections)
			stream, _, err := wsDial(t, ts.serve, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer stream.CloseNow()
			if r := wsCall(t, stream, `{"jsonrpc":"2.0","id":1,"method":"events.subscribe","params":{"topics":["test.*"]}}`); r.Error != nil {
				t.Fatal(r.Error)
			}
			calls, _, err := wsDial(t, ts.serve, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer calls.CloseNow()
			if code, r := ts.serve.call(t, "server.status", nil, nil); code != 200 || result[Status](t, r).You.Admission != TailscaleOwner {
				t.Fatal(code, r)
			}
			next := peer(1, owner)
			switch change {
			case "caller_tag":
				next = peer(9, "tagged-devices")
				next.Node.Tags = []string{"tag:dev"}
			case "caller_node":
				next.Node.StableID = "replacement"
			case "owner_id":
				next = peer(2, owner)
			case "owner_login":
				next = peer(1, "new@example.com")
			}
			ts.who.Store(&next)
			changed.Store(true)
			if code, _ := ts.serve.call(t, "fixture.change", nil, nil); code != 403 {
				t.Errorf("old HTTP got %d", code)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if err := calls.Write(ctx, websocket.MessageText, []byte(`{"jsonrpc":"2.0","id":2,"method":"fixture.change"}`)); err != nil {
				t.Fatal(err)
			}
			if err := ts.Publish("test.private", map[string]string{"value": "secret"}); err != nil {
				t.Fatal(err)
			}
			for _, conn := range []*websocket.Conn{calls, stream} {
				if _, data, err := conn.Read(ctx); err == nil || ctx.Err() != nil {
					t.Errorf("previous owner still receives frames: %s %v", data, err)
				}
			}
			if writes.Load() != 0 {
				t.Errorf("%d mutations after transition", writes.Load())
			}
			if code, r := newClient("tcp", ts.serve.addr).call(t, "server.status", nil, nil); code != 200 || r.Error != nil {
				t.Fatal("new connection", code, r.Error)
			}
		})
	}
}

func TestOwnerRevokedDuringDispatch(t *testing.T) {
	var changed atomic.Bool
	ts := newTestServer(t, func(cfg *Config, s *Server) {
		if cfg != nil {
			cfg.Probes.Tailscale = func(ctx context.Context) (tailscale.Status, error) {
				st, _ := fakeProbes().Tailscale(ctx)
				if changed.Load() {
					st.Self.Tags = []string{"tag:dev"}
				}
				return st, nil
			}
			return
		}
		rpc.Register(s.reg, rpc.Spec{Name: "fixture.change", Summary: "fixture", Safety: rpc.Mutating}, func(context.Context, struct{}) (string, error) { changed.Store(true); return "private", nil })
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	target, err := atelier.Resolve(ctx, "http://"+ts.serve.addr)
	if err != nil {
		t.Fatal(err)
	}
	c := atelier.New(target)
	defer c.Close()
	var lost *atelier.LostReply
	if raw, err := c.Call(ctx, "fixture.change", nil); !errors.As(err, &lost) || len(raw) > 0 || !changed.Load() || ctx.Err() != nil {
		t.Fatalf("result %s err %v", raw, err)
	}
}

func TestHelpRechecksBeforeDelivery(t *testing.T) {
	for _, route := range []string{"/api/help", "/llms.txt"} {
		for _, change := range []string{"remove", "unavailable"} {
			t.Run(route+"/"+change, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "fleet.json")
				if err := os.WriteFile(path, []byte(`{"vm_node_id":"nWS1","vm_tag":"tag:dev","manager_node_id":"nMAC","manager_login":"me@example.com","manager_user_id":1}`), 0600); err != nil {
					t.Fatal(err)
				}
				var fail atomic.Bool
				started, release := make(chan struct{}, 1), make(chan struct{})
				ts := newTestServer(t, func(cfg *Config, s *Server) {
					if cfg != nil {
						cfg.FleetPolicyPath = path
						cfg.Probes.Tailscale = func(ctx context.Context) (tailscale.Status, error) {
							if fail.Load() {
								return tailscale.Status{}, errors.New("probe failed")
							}
							st, _ := fakeProbes().Tailscale(ctx)
							st.Self.Tags = []string{"tag:dev"}
							return st, nil
						}
						return
					}
					s.AddCapability("slow", func(ctx context.Context) bool {
						started <- struct{}{}
						select {
						case <-release:
							return true
						case <-ctx.Done():
							return false
						}
					})
					rpc.Register(s.reg, rpc.Spec{Name: "fixture.private", Summary: "secret", Capability: "slow", Safety: rpc.ReadOnly}, func(context.Context, struct{}) (struct{}, error) { return struct{}{}, nil })
				})
				ts.serve.http.Transport.(*http.Transport).DisableKeepAlives = false
				t.Cleanup(ts.serve.http.CloseIdleConnections)
				ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
				defer cancel()
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+ts.serve.addr+route, nil)
				if err != nil {
					t.Fatal(err)
				}
				done := make(chan *http.Response, 1)
				go func() { resp, _ := ts.serve.http.Do(req); done <- resp }()
				select {
				case <-started:
				case <-ctx.Done():
					t.Fatal("help never reached capability")
				}
				want := 403
				if change == "remove" {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				} else {
					fail.Store(true)
					want = 503
				}
				close(release)
				resp := <-done
				if resp == nil {
					t.Fatal("missing response")
				}
				defer resp.Body.Close()
				data, err := io.ReadAll(resp.Body)
				if err != nil || resp.StatusCode != want || !resp.Close || strings.Contains(string(data), "fixture.private") {
					t.Fatalf("help: HTTP %d, close %v, %d bytes, %v", resp.StatusCode, resp.Close, len(data), err)
				}
			})
		}
	}
}

func TestLocalCallsSkipTailnetValidation(t *testing.T) {
	var probes atomic.Int32
	ts := newTestServer(t, func(cfg *Config, _ *Server) {
		if cfg != nil {
			cfg.Probes.Tailscale = func(context.Context) (tailscale.Status, error) {
				probes.Add(1)
				return tailscale.Status{}, errors.New("unavailable")
			}
		}
	})
	if code, r := ts.socket.call(t, "server.ping", nil, nil); code != 200 || r.Error != nil {
		t.Fatal(code, r.Error)
	}
	if resp, _ := ts.socket.do(t, http.MethodGet, "/api/help", nil, nil); resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	conn, _, err := wsDial(t, ts.socket, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	if r := wsCall(t, conn, `{"jsonrpc":"2.0","id":1,"method":"events.subscribe","params":{"topics":["test.*"]}}`); r.Error != nil {
		t.Fatal(r.Error)
	}
	if err := ts.Publish("test.local", struct{}{}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, data, err := conn.Read(ctx); err != nil || !strings.Contains(string(data), "test.local") || probes.Load() != 0 {
		t.Fatal(string(data), err, probes.Load())
	}
}

// Hold the first wave of probes until the server has read every request.
// The WebSocket control ping behind them gives us a barrier without sleeps.
func TestOwnerWebSocketBurst(t *testing.T) {
	full, release := make(chan struct{}), make(chan struct{})
	var probes, active atomic.Int32
	ts := newTestServer(t, func(cfg *Config, _ *Server) {
		if cfg == nil {
			return
		}
		cfg.WhoIs = func(ctx context.Context, _ netip.Addr) (tailscale.WhoIs, error) {
			if n := active.Add(1); n > maxIdentifying {
				t.Errorf("%d simultaneous identity probes", n)
			}
			defer active.Add(-1)
			n := probes.Add(1)
			if n > 1 { // Allow the handshake.
				if n == 1+maxIdentifying {
					close(full)
				}
				select {
				case <-release:
				case <-ctx.Done():
					return tailscale.WhoIs{}, ctx.Err()
				}
			}
			return peer(1, owner), nil
		}
	})
	conn, _, err := wsDial(t, ts.serve, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for id := range wsMaxCalls {
		data := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"server.ping"}`, id)
		if err := conn.Write(ctx, websocket.MessageText, []byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-full:
	case <-ctx.Done():
		t.Fatal("identity probes did not fill the available slots")
	}
	barrier := make(chan error, 1)
	go func() {
		barrier <- conn.Ping(ctx)
		close(release)
	}()
	seen := map[string]bool{}
	for range wsMaxCalls {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var r rpc.Response
		if err := json.Unmarshal(data, &r); err != nil {
			t.Fatal(err)
		}
		if r.Error != nil || !result[Pong](t, r).Pong || seen[string(r.ID)] {
			t.Errorf("unexpected reply %s", data)
		}
		seen[string(r.ID)] = true
	}
	if err := <-barrier; err != nil {
		t.Fatal(err)
	}
	// A fresh check for both dispatch and delivery, plus the handshake.
	if got := probes.Load(); got != 1+2*wsMaxCalls {
		t.Errorf("got %d identity probes, want %d", got, 1+2*wsMaxCalls)
	}
}
