package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/jeremytondo/atelier/internal/fleet"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/osapi"
	"github.com/jeremytondo/atelier/internal/rpc"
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
		{"future", []string{"16"}},
		{"duplicate", []string{"9", "7"}},
		{"malformed", []string{"9, 7"}},
		{"previous", []string{"9"}},
		{"baseline", []string{"10"}},
		{"current", []string{"15"}},
	} {
		compatible := tc.name == "current" || tc.name == "baseline"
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
						if compatible && c.method != "tools.update" {
							continue
						}
						r := send(c.method, c.params)
						if !compatible {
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
				if !compatible {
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
					if !r.valid() || json.Unmarshal(r.Result, &doc) != nil || doc.Available != compatible || !doc.Available && doc.Reason != "incompatible_revision" || !strings.Contains(string(r.Result), "Atelier-API-Revision") {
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
	c.SetReadLimit(1 << 20) // The full help catalog exceeds the WebSocket library’s 32 KiB default.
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

// A relay must check its caller before stamping a fresh request. In particular,
// the revision sent by an older relay is insufficient even at the final hop.
func TestGuestChangeRevision(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	local, peer := fleetServer(t)
	methods := []string{"mac_test.console", "mac_test.inventory", "mac_test.preflight", "mac_test.prepare", "mac_test.cancel_preparation", "mac_test.remove_image", "mac_test.attend", "mac_test.start", "mac_test.exec", "mac_test.capture", "mac_test.stop", "vm.create", "vm.exec", "vm.input", "vm.delete"}
	var dispatched atomic.Int32
	for _, ts := range []*testserver.Server{local, peer} {
		for _, name := range methods {
			safety := rpc.Mutating
			if !rpc.ChangesState(name) && !job.StartsChange(name) {
				safety = rpc.ReadOnly
			}
			rpc.Register(ts.Registry(), rpc.Spec{Name: name, Safety: safety, RequireRevision: true, Summary: "Record dispatch."}, func(context.Context, struct{}) (job.Snapshot, error) {
				dispatched.Add(1)
				snap := job.ExampleStart(name)
				snap.HostID = ts.HostID()
				return snap, nil
			})
		}
	}
	target := "unix://" + local.Socket
	for _, revision := range [][]string{nil, {"10"}, {"11"}, {"12"}, {"13"}, {"14"}, {"15"}} {
		for _, transport := range []string{"post", "websocket"} {
			call := func(method, params string) peerReply { return peerPOSTRevision(t, target, method, params, revision...) }
			if transport == "websocket" {
				call = wireSession(t, local.Socket, revision)
			}
			version := 0
			if len(revision) == 1 {
				version, _ = strconv.Atoi(revision[0])
			}
			all := call("host.call", `{"hosts":["ws1"],"method":"help.all"}`)
			var catalog rpc.Catalog
			if json.Unmarshal(all.Result, &catalog) != nil {
				t.Fatalf("relay catalog: %v", all.Error)
			}
			if !slices.ContainsFunc(catalog.Methods, func(doc rpc.MethodDoc) bool {
				return doc.Name == "mac_test.exec" && doc.Available == (version >= 12)
			}) {
				t.Fatalf("wrong guest availability in relay catalog for %v", revision)
			}
			for _, name := range methods {
				current := version >= rpc.MinRevision(name)
				for _, dst := range []string{"", "@self", "ws1"} {
					method, params := name, "{}"
					if dst != "" {
						method, params = "host.call", fmt.Sprintf(`{"hosts":[%q],"method":%q}`, dst, name)
					}
					help, query := "help.method", fmt.Sprintf(`{"method":%q}`, name)
					if dst != "" {
						help, query = "host.call", fmt.Sprintf(`{"hosts":[%q],"method":"help.method","params":%s}`, dst, query)
					}
					doc := call(help, query)
					var live rpc.MethodDoc
					if json.Unmarshal(doc.Result, &live) != nil || live.Available != current || !current && live.UnavailableReason != "incompatible_revision" {
						t.Fatalf("%v %s %s discovery: %s", revision, dst, name, doc.Result)
					}
					before := dispatched.Load()
					r := call(method, params)
					if current {
						if !r.valid() || r.Error != nil || dispatched.Load() != before+1 {
							t.Fatalf("%s %s %s dispatch: %+v", transport, dst, name, r)
						}
					} else if !r.valid() || r.Error == nil || r.Error.Data.Code != "not_supported" || !strings.Contains(r.Error.Message, "Atelier-API-Revision") || dispatched.Load() != before {
						t.Fatalf("%v %s %s %s: %s %+v", revision, transport, dst, name, r.Result, r.Error)
					}
				}
			}
		}
	}
	checkAvailable(t, target, "mac_test.exec")
	for _, name := range methods {
		before := dispatched.Load()
		out, detail, code := cli(t, "", "--endpoint", target, "api", "call", "host.call", fmt.Sprintf(`{"hosts":["ws1"],"method":%q}`, name))
		if code != 0 || dispatched.Load() != before+1 {
			t.Fatalf("relay %s: %s %s", name, out, detail)
		}
	}
}

func checkAvailable(t *testing.T, target, method string) {
	t.Helper()
	for _, args := range [][]string{{"api", "list"}, {"api", "describe", method}} {
		out, detail, code := cli(t, "", append([]string{"--endpoint", target, "--json"}, args...)...)
		var catalog rpc.Catalog
		if args[1] == "describe" {
			catalog.Methods = make([]rpc.MethodDoc, 1)
			if err := json.Unmarshal([]byte(out), &catalog.Methods[0]); err != nil {
				t.Fatal(err, detail)
			}
		} else if err := json.Unmarshal([]byte(out), &catalog); err != nil {
			t.Fatal(err, detail)
		}
		found := false
		for _, doc := range catalog.Methods {
			if doc.Name == method && doc.Available {
				found = true
			}
		}
		if code != 0 || !found {
			t.Fatalf("%v: %s unavailable: %d %s", args, method, code, detail)
		}
	}
}

// Model deployed revision 10 and offline-only revision 11 destinations
// during discovery. Reject guest writes at the CLI or relay before sending them.
func TestOlderGuestPeer(t *testing.T) {
	for _, revision := range []string{"10", "11"} {
		t.Run(revision, func(t *testing.T) { checkOlderGuestPeer(t, revision) })
	}
}

func checkOlderGuestPeer(t *testing.T, revision string) {
	t.Setenv("HOME", t.TempDir())
	peer := startServer(t)
	serveTools(t, peer)
	var sent atomic.Int32
	old := recoveryProxy(t, peer, func(w http.ResponseWriter, r *http.Request, method string, next http.Handler) {
		want := "10"
		if method == "help.all" {
			want = revision
		}
		if r.Header.Get(rpc.RevisionHeader) != want {
			t.Errorf("%s sent revision %q", method, r.Header.Get(rpc.RevisionHeader))
		}
		switch method {
		case "server.status":
			var req rpc.Request
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
				return
			}
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"api_revision":%s,"api_min_revision":10,"host_id":%q,"instance_id":%q}}`, req.ID, revision, peer.HostID(), peer.InstanceID())
		case "mac_test.start", "mac_test.exec", "mac_test.capture", "mac_test.stop", "host.call":
			sent.Add(1)
			http.Error(w, "unexpected dispatch", 500)
		default:
			next.ServeHTTP(w, r)
		}
	})
	local := testserver.StartWith(t, testserver.Options{Hostname: "mini"})
	fleet.Register(local.Server, fleet.Config{Source: func(context.Context) ([]fleet.Peer, error) { return []fleet.Peer{{Host: "ws1", Target: old.host}}, nil }})
	relay := "unix://" + local.Socket
	testutil.WaitFor(t, 5*time.Second, func() bool {
		return strings.Contains(string(peerPOST(t, relay, "host.list", `{"hosts":["ws1"]}`).Result), `"status":"online"`)
	})
	for _, name := range []string{"mac_test.start", "mac_test.exec", "mac_test.capture", "mac_test.stop"} {
		inner := fmt.Sprintf(`{"hosts":["ws1"],"method":%q}`, name)
		for _, args := range [][]string{{old.host, name, "{}"}, {old.host, "host.call", inner}, {relay, "host.call", inner}} {
			out, detail, code := cli(t, "", "--endpoint", args[0], "api", "call", args[1], args[2])
			if code != 4 || !strings.Contains(detail, "API revision") || sent.Load() != 0 {
				t.Fatalf("%v: %d %s %s", args, code, out, detail)
			}
		}
	}
	checkAvailable(t, old.host, "tools.update")
	wait := func(raw []byte) {
		t.Helper()
		var snap job.Snapshot
		if json.Unmarshal(raw, &snap) != nil || snap.JobID == "" {
			t.Fatal(string(raw))
		}
		if r := peerPOST(t, old.host, "job.wait", fmt.Sprintf(`{"job_id":%q,"timeout":"5s"}`, snap.JobID)); !strings.Contains(string(r.Result), `"state":"succeeded"`) {
			t.Fatal(string(r.Result), r.Error)
		}
	}
	out, detail, code := cli(t, "", "--endpoint", old.host, "--json", "tools", "update", "--no-wait")
	if code != 0 {
		t.Fatalf("tools.update: %d %s %s", code, out, detail)
	}
	wait([]byte(out))
	for _, method := range []string{"help.all", "help.method", "tools.update"} {
		params := "{}"
		if method == "help.method" {
			params = `{"method":"tools.update"}`
		}
		r := peerPOSTRevision(t, relay, "host.call", fmt.Sprintf(`{"hosts":["ws1"],"method":%q,"params":%s}`, method, params), "11")
		if !r.valid() || r.Error != nil || !strings.Contains(string(r.Result), "tools.update") {
			t.Fatalf("relay %s: %s %+v", method, r.Result, r.Error)
		}
		if method == "tools.update" {
			wait(r.Result)
		}
	}
}
