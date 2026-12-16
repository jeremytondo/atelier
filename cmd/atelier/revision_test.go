package main

import (
	"context"
	"encoding/json"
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
	"github.com/coder/websocket/wsjson"

	"github.com/jeremytondo/atelier/internal/fleet"
	"github.com/jeremytondo/atelier/internal/osapi"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
)

// Use raw wire requests, including the unversioned envelopes an older
// generic CLI sends. A relay must check before lending its own revision.
func TestChangeRevision(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	local, peer := fleetServer(t)
	homes := map[string]string{}
	for host, ts := range map[string]*testserver.Server{"mini": local, "ws1": peer} {
		homes[host] = serveTools(t, ts)
		serveServices(t, ts, &fakeSystemd{})
		osapi.Register(ts.Server, osapi.Config{Available: func() bool { return true }, Runner: updatableOS().runner})
	}
	target := "unix://" + local.Socket
	changes := []struct{ method, params string }{
		{"tools.update", "{}"}, {"service.restart", `{"name":"rex"}`}, {"service.repair", `{"name":"t3"}`},
		{"os.update", "{}"}, {"os.switch", `{"channel":"dev"}`}, {"os.rollback", "{}"}, {"os.reboot", "{}"},
	}
	for _, tc := range []struct {
		name   string
		values []string
	}{
		{"missing", nil},
		{"old", []string{"7"}},
		{"future", []string{"11"}},
		{"duplicate", []string{"9", "7"}},
		{"malformed", []string{"9, 7"}},
		{"previous", []string{"9"}},
		{"current", []string{"10"}},
	} {
		for _, transport := range []string{"post", "websocket"} {
			t.Run(tc.name+"/"+transport, func(t *testing.T) {
				call := func(method, params string) peerReply {
					return peerPOSTRevision(t, target, method, params, tc.values...)
				}
				if transport == "websocket" {
					call = wireSession(t, local.Socket, tc.values)
				}
				for _, dst := range []string{"", "mini", "ws1"} {
					send := func(method, params string) peerReply {
						if dst == "" {
							return call(method, params)
						}
						return call("host.call", fmt.Sprintf(`{"hosts":[%q],"method":%q,"params":%s}`, dst, method, params))
					}
					if r := send("server.status", "{}"); !r.valid() || r.Error != nil {
						t.Fatalf("read on %q: %+v", dst, r)
					}
					for _, c := range changes {
						if tc.name == "current" && c.method != "tools.update" {
							continue
						}
						r := send(c.method, c.params)
						if tc.name != "current" {
							if !r.valid() || r.Error == nil || r.Error.Data.Code != "not_supported" || !strings.Contains(r.Error.Message, "Atelier-API-Revision") {
								t.Fatalf("%q %s returned %s error %+v", dst, c.method, r.Result, r.Error)
							}
							continue
						}
						var accepted struct {
							ID string `json:"job_id"`
						}
						if !r.valid() || json.Unmarshal(r.Result, &accepted) != nil || accepted.ID == "" {
							t.Fatalf("start %q: %s %+v", dst, r.Result, r.Error)
						}
						w := send("job.wait", fmt.Sprintf(`{"job_id":%q,"timeout":"5s"}`, accepted.ID))
						if !strings.Contains(string(w.Result), `"state":"succeeded"`) {
							t.Fatalf("wait %s %+v", w.Result, w.Error)
						}
					}
				}
				if tc.name != "current" {
					for host, home := range homes {
						if _, err := os.Stat(filepath.Join(home, "calls")); !os.IsNotExist(err) {
							t.Fatalf("mise dispatched on %s", host)
						}
					}
					if len(local.Jobs().List(""))+len(peer.Jobs().List("")) != 0 {
						t.Fatal("job dispatched without a compatible revision")
					}
				}
				for _, c := range changes {
					r := call("help.method", fmt.Sprintf(`{"method":%q}`, c.method))
					var doc struct {
						Available bool
						Reason    string `json:"unavailable_reason"`
					}
					if !r.valid() || json.Unmarshal(r.Result, &doc) != nil || doc.Available != (tc.name == "current") || !doc.Available && doc.Reason != "incompatible_revision" || !strings.Contains(string(r.Result), "Atelier-API-Revision") {
						t.Fatalf("discovery of %s: %+v error %+v", c.method, doc, r.Error)
					}
				}
			})
		}
	}
}

func wireSession(t *testing.T, socket string, revisions []string) func(string, string) peerReply {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	local := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "unix", socket)
	}}}
	t.Cleanup(local.CloseIdleConnections)
	headers := http.Header{}
	for _, revision := range revisions {
		headers.Add("Atelier-API-Revision", revision)
	}
	c, _, err := websocket.Dial(ctx, "ws://atelier/ws", &websocket.DialOptions{HTTPClient: local, HTTPHeader: headers})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.CloseNow() })
	return func(method, params string) peerReply {
		t.Helper()
		request := fmt.Sprintf(`{"jsonrpc":"2.0","id":"app","method":%q,"params":%s}`, method, params)
		if err := c.Write(ctx, websocket.MessageText, []byte(request)); err != nil {
			t.Fatal(err)
		}
		var r peerReply
		if err := wsjson.Read(ctx, c, &r); err != nil {
			t.Fatal(err)
		}
		return r
	}
}

// Older servers ignore a new header. Both a current CLI and a current
// relay must check the actual destination before sending the mutation.
func TestChangeRevisionOldServer(t *testing.T) {
	peer := startServer(t)
	run := compiledCLI(t, peer.Socket)
	t.Setenv("HOME", t.TempDir())
	var live struct {
		HostID string `json:"host_id"`
	}
	if err := json.Unmarshal(peerPOST(t, "unix://"+peer.Socket, "server.status", "{}").Result, &live); err != nil {
		t.Fatal(err)
	}
	var sent atomic.Int32
	old := recoveryProxy(t, peer, func(w http.ResponseWriter, r *http.Request, method string, next http.Handler) {
		switch method {
		case "server.status":
			var req struct{ ID json.RawMessage }
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
				return
			}
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"api_revision":9,"api_min_revision":9,"host_id":%q,"instance_id":"original"}}`, req.ID, live.HostID)
		case "tools.update", "host.call", "atelier.update", "rex.focus":
			sent.Add(1)
			http.Error(w, "unexpected dispatch", 500)
		default:
			next.ServeHTTP(w, r)
		}
	})
	local := testserver.StartWith(t, testserver.Options{Hostname: "mini"})
	fleet.Register(local.Server, fleet.Config{Source: func(context.Context) ([]fleet.Peer, error) {
		return []fleet.Peer{{Host: "ws1", Target: old.host}}, nil
	}})
	relay := "unix://" + local.Socket
	testutil.WaitFor(t, 5*time.Second, func() bool {
		r := peerPOST(t, relay, "host.list", `{"hosts":["ws1"]}`)
		return strings.Contains(string(r.Result), `"status":"online"`)
	})
	t.Setenv("ATELIER_SOCKET", local.Socket)
	for _, args := range [][]string{{"hosts", "--host", "ws1", "--json"}, {"version", "--endpoint", old.host, "--json"}, {"status", "--endpoint", old.host, "--json"}} {
		out, detail, code := cli(t, "", args...)
		if (code == 0) != (args[0] == "hosts") || !strings.Contains(out, "incompatible") || !strings.Contains(out, live.HostID) {
			t.Fatal(args, code, out, detail)
		}
	}
	for _, args := range [][]string{
		{"--endpoint", old.host, "update"},
		{"--endpoint", old.host, "api", "call", "rex.focus"},
		{"--endpoint", old.host, "api", "call", "tools.update"},
		{"--endpoint", old.host, "tools", "update"},
		{"--endpoint", old.host, "api", "call", "host.call", `{"hosts":["ws1"],"method":"tools.update"}`},
		{"--endpoint", relay, "api", "call", "host.call", `{"hosts":["ws1"],"method":"tools.update"}`},
	} {
		out, stderr, code := run(t, args...)
		if args[1] == old.host && (!strings.Contains(stderr, "confirm all active work has finished") || !strings.Contains(stderr, "atelier --host @self server restart") || !strings.Contains(stderr, "atelier --host @self status --json")) {
			t.Fatal(stderr)
		}
		if code != 4 || out != "" || !strings.Contains(stderr, "API revision") || sent.Load() != 0 {
			t.Fatalf("%v exit %d stdout %s stderr %s, %d dispatches", args, code, out, stderr, sent.Load())
		}
	}
}
