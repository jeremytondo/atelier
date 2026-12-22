package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/go-cmp/cmp"

	"github.com/jeremytondo/atelier/internal/host"
	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/version"
)

const (
	owner      = "me@example.com"
	testCommit = "3cf51890a1b2c3d4e5f60718293a4b5c6d7e8f90"
)

func fakeProbes() host.Probes {
	return host.Probes{
		Hostname: func() (string, error) { return "ws1", nil },
		VM:       func(context.Context) bool { return false },
		OSImage:  func() (string, bool) { return "v0.2.1", true },
		Tailscale: func(context.Context) (tailscale.Status, error) {
			return tailscale.Status{
				BackendState: "Running",
				Self:         &tailscale.Node{ID: "nWS1", DNSName: "ws1.example.ts.net.", TailscaleIPs: []string{"100.64.0.1", "fd7a:115c:a1e0::1"}, UserID: 1},
				User:         map[string]tailscale.UserProfile{"1": {ID: 1, LoginName: owner}},
			}, nil
		},
		Build: func() version.Info { return version.Info{Version: "v0.4.0", Commit: testCommit} },
	}
}

// peer is what `tailscale whois` says of a connection from another machine
// of user, mac.
func peer(user int64, login string) tailscale.WhoIs {
	return tailscale.WhoIs{
		Node:        &tailscale.WhoIsNode{StableID: "nMAC", Name: "mac.example.ts.net.", User: user},
		UserProfile: &tailscale.UserProfile{ID: user, LoginName: login, DisplayName: "Me"},
	}
}

type testServer struct {
	*Server
	dir    string
	socket *client // server.sock
	serve  *client // the tailnet listener
	// who is what `tailscale whois` says of each new tailnet connection:
	// the owner's other machine, peer(1, owner), unless a test says
	// otherwise.
	who atomic.Pointer[tailscale.WhoIs]
}

// newTestServer configures a server on a temporary socket, and the tailnet
// listener on 127.0.0.1, as if it were the machine's tailnet address, with
// fake probes, letting configure adjust it before it starts. Its tailnet
// callers come from 127.0.0.1 too, which LoopbackPeers lets pass for
// another machine.
func newTestServer(t *testing.T, configure func(*Config, *Server)) *testServer {
	t.Helper()
	dir := testutil.SocketDir(t)
	ts := &testServer{dir: dir}
	ts.who.Store(new(peer(1, owner)))
	cfg := Config{
		SocketPath:    filepath.Join(dir, "run", "server.sock"),
		TailnetPort:   "0",
		HostIDPath:    filepath.Join(dir, "state", "host_id"),
		Probes:        fakeProbes(),
		TailnetAddrs:  loopbackTailnet,
		LoopbackPeers: true,
		WhoIs: func(context.Context, netip.Addr) (tailscale.WhoIs, error) {
			return *ts.who.Load(), nil
		},
	}
	if configure != nil {
		configure(&cfg, nil)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if configure != nil {
		configure(nil, s)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	})
	ts.Server, ts.socket = s, newClient("unix", cfg.SocketPath)
	if addrs, _, _ := s.tailnetState(); len(addrs) > 0 {
		ts.serve = newClient("tcp", addrs[0])
	}
	return ts
}

// loopbackTailnet stands in for the machine's tailnet addresses.
func loopbackTailnet(context.Context) ([]netip.Addr, error) {
	return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
}

// waitTailnet waits a few seconds for the tailnet listener's addresses, and
// why it isn't bound at more or can't tell, to be as done says, and returns
// its addresses.
func waitTailnet(t *testing.T, s *Server, done func(addrs []string, problem, warning string) bool) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		addrs, problem, warning := s.tailnetState()
		if done(addrs, problem, warning) || time.Now().After(deadline) {
			return addrs
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// bound is how many addresses waitTailnet waits for.
func bound(n int) func([]string, string, string) bool {
	return func(addrs []string, _, _ string) bool { return len(addrs) == n }
}

// client talks HTTP to the server over a Unix socket, or TCP to the
// tailnet listener. Over TCP it opens a connection for every request, so
// each is identified anew.
type client struct {
	addr string
	tcp  bool
	http *http.Client
}

// host is what the client's requests name as their Host: the tailnet
// listener's address, or anything over server.sock.
func (c *client) host() string {
	if c.tcp {
		return c.addr
	}
	return "atelier"
}

func newClient(network, addr string) *client {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, network, addr)
		},
		DisableKeepAlives: network == "tcp",
	}
	return &client{addr: addr, tcp: network == "tcp", http: &http.Client{Transport: transport}}
}

// spoofHeader is the identity headers Tailscale Serve set, which nothing
// trusts any more.
func spoofHeader(login string) http.Header {
	return http.Header{"Tailscale-User-Login": {login}, "Tailscale-User-Name": {"Me"}}
}

func (c *client) do(t *testing.T, method, path string, body []byte, header http.Header) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, "http://"+c.host()+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header[k] = v
	}
	resp, err := c.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, data
}

// call makes a JSON-RPC call over POST /rpc and decodes the response. It
// sends Content-Type: application/json unless header sets one.
func (c *client) call(t *testing.T, method string, params any, header http.Header) (int, rpc.Response) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		t.Fatal(err)
	}
	header = header.Clone()
	if header == nil {
		header = http.Header{}
	}
	if _, ok := header["Content-Type"]; !ok {
		header.Set("Content-Type", "application/json")
	}
	resp, data := c.do(t, http.MethodPost, "/rpc", body, header)
	var r rpc.Response
	if err := json.Unmarshal(data, &r); err != nil {
		t.Fatalf("decoding %s response %q: %v", method, data, err)
	}
	return resp.StatusCode, r
}

func result[T any](t *testing.T, r rpc.Response) T {
	t.Helper()
	if r.Error != nil {
		t.Fatalf("call failed: %+v", r.Error)
	}
	var v T
	if err := json.Unmarshal(r.Result, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestEndpoints(t *testing.T) {
	ts := newTestServer(t, nil)
	for name, tt := range map[string]struct {
		c      *client
		header http.Header
	}{
		"server.sock": {ts.socket, nil},
		"tailnet":     {ts.serve, nil},
	} {
		t.Run(name, func(t *testing.T) {
			resp, body := tt.c.do(t, http.MethodGet, "/healthz", nil, tt.header)
			if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(body)) != `{"status":"ok"}` {
				t.Errorf("/healthz = %d %q", resp.StatusCode, body)
			}

			resp, body = tt.c.do(t, http.MethodGet, "/api/help", nil, tt.header)
			if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/json" {
				t.Fatalf("/api/help = %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
			}
			var catalog rpc.Catalog
			if err := json.Unmarshal(body, &catalog); err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, m := range catalog.Methods {
				names = append(names, m.Name)
				if wantSafety := map[bool]rpc.Safety{true: rpc.Mutating, false: rpc.ReadOnly}[m.Name == "job.cancel" || strings.HasPrefix(m.Name, "provider.")]; m.Safety != wantSafety {
					t.Errorf("%s is %s, want %s", m.Name, m.Safety, wantSafety)
				}
			}
			want := []string{"events.subscribe", "events.unsubscribe", "help.all", "help.method", "host.status", "job.cancel", "job.get", "job.list", "job.wait", "provider.register", "provider.unregister", "server.ping", "server.status", "server.whoami"}
			if diff := cmp.Diff(want, names); diff != "" {
				t.Errorf("/api/help methods (-want +got):\n%s", diff)
			}

			resp, body = tt.c.do(t, http.MethodGet, "/llms.txt", nil, tt.header)
			if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/markdown") {
				t.Fatalf("/llms.txt = %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
			}
			for _, m := range want {
				if !strings.Contains(string(body), "\n### "+m+"\n") {
					t.Errorf("/llms.txt doesn't document %s", m)
				}
			}

			resp, _ = tt.c.do(t, http.MethodGet, "/rpc", nil, tt.header)
			if resp.StatusCode != http.StatusMethodNotAllowed {
				t.Errorf("GET /rpc = %d, want 405", resp.StatusCode)
			}
		})
	}
}

func TestServerStatus(t *testing.T) {
	ts := newTestServer(t, nil)
	code, r := ts.socket.call(t, "server.status", map[string]any{}, nil)
	if code != http.StatusOK {
		t.Fatalf("status code %d", code)
	}
	// Decode strictly into the documented shape.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(r.Result, &raw); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"atelier_version", "commit", "dirty", "api_revision", "api_min_revision", "host_id", "instance_id", "pid", "started_at", "capabilities", "listeners", "you"} {
		if _, ok := raw[field]; !ok {
			t.Errorf("server.status lacks %q", field)
		}
	}
	if string(raw["dirty"]) != "false" {
		t.Errorf("dirty = %s, want false", raw["dirty"])
	}
	st := result[Status](t, r)

	hostID, err := os.ReadFile(filepath.Join(ts.dir, "state", "host_id"))
	if err != nil {
		t.Fatal(err)
	}
	if st.HostID != strings.TrimSpace(string(hostID)) {
		t.Errorf("host_id = %q, want the persisted %q", st.HostID, hostID)
	}
	if st.InstanceID == "" || st.InstanceID == st.HostID {
		t.Errorf("instance_id = %q", st.InstanceID)
	}
	if st.APIRevision != 14 || st.APIMinRevision != 10 {
		t.Errorf("api_revision = %d, api_min_revision = %d; want 14, 10", st.APIRevision, st.APIMinRevision)
	}
	if st.AtelierVersion != "v0.4.0" || st.Commit != testCommit || st.Dirty || st.PID != os.Getpid() || st.StartedAt.IsZero() {
		t.Errorf("atelier_version = %q, commit = %q, dirty = %v, pid = %d, started_at = %v", st.AtelierVersion, st.Commit, st.Dirty, st.PID, st.StartedAt)
	}
	if diff := cmp.Diff([]string{"server", "help", "host", "events", "job"}, st.Capabilities); diff != "" {
		t.Errorf("capabilities (-want +got):\n%s", diff)
	}
	wantListeners := []ListenerInfo{
		{Endpoint: "unix://" + filepath.Join(ts.dir, "run", "server.sock"), Admission: PeerCredentials, Primary: true},
		{Endpoint: "tailnet://:0", Admission: TailscaleOwner, Addresses: []string{ts.serve.addr}},
	}
	if diff := cmp.Diff(wantListeners, st.Listeners); diff != "" {
		t.Errorf("listeners (-want +got):\n%s", diff)
	}
	uid := os.Getuid()
	wantYou := Caller{Transport: "unix", Admission: PeerCredentials, UID: &uid, PID: os.Getpid()}
	if diff := cmp.Diff(wantYou, st.You); diff != "" {
		t.Errorf("you (-want +got):\n%s", diff)
	}
	if !strings.Contains(string(raw["listeners"]), `"primary":true}`) || strings.Count(string(raw["listeners"]), "primary") != 1 {
		t.Errorf("listeners = %s, want primary only on server.sock", raw["listeners"])
	}

	// Schema docs for commit (optional string) and dirty (required bool).
	_, hr := ts.socket.call(t, "help.method", map[string]string{"method": "server.status"}, nil)
	doc := result[rpc.MethodDoc](t, hr)
	commitSchema := doc.Result.Properties["commit"]
	dirtySchema := doc.Result.Properties["dirty"]
	if commitSchema == nil || commitSchema.Type != "string" || commitSchema.Description == "" || slices.Contains(doc.Result.Required, "commit") {
		t.Errorf("commit schema = %+v (required=%v), want optional documented string", commitSchema, doc.Result.Required)
	}
	if dirtySchema == nil || dirtySchema.Type != "boolean" || dirtySchema.Description == "" || !slices.Contains(doc.Result.Required, "dirty") {
		t.Errorf("dirty schema = %+v (required=%v), want required documented boolean", dirtySchema, doc.Result.Required)
	}

	t.Run("dirty build", func(t *testing.T) {
		dts := newTestServer(t, func(cfg *Config, _ *Server) {
			if cfg != nil {
				cfg.Probes.Build = func() version.Info {
					return version.Info{Version: "devel-" + testCommit + "-dirty", Commit: testCommit, Dirty: true}
				}
			}
		})
		_, r := dts.socket.call(t, "server.status", nil, nil)
		st := result[Status](t, r)
		if st.Commit != testCommit || !st.Dirty || st.APIRevision != 14 || st.APIMinRevision != 10 {
			t.Errorf("dirty server.status = %+v", st)
		}
	})

	t.Run("no vcs metadata omits commit", func(t *testing.T) {
		nts := newTestServer(t, func(cfg *Config, _ *Server) {
			if cfg != nil {
				cfg.Probes.Build = func() version.Info {
					return version.Info{Version: "devel"}
				}
			}
		})
		_, r := nts.socket.call(t, "server.status", nil, nil)
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(r.Result, &raw); err != nil {
			t.Fatal(err)
		}
		if _, ok := raw["commit"]; ok {
			t.Errorf("commit should be omitted when empty, got %s", raw["commit"])
		}
		if string(raw["dirty"]) != "false" {
			t.Errorf("dirty = %s, want false", raw["dirty"])
		}
	})
}

func TestInstanceIDChangesHostIDStays(t *testing.T) {
	dir := testutil.SocketDir(t)
	idPath := filepath.Join(dir, "host_id")
	var hostIDs, instanceIDs []string
	for range 2 {
		s, err := New(Config{SocketPath: filepath.Join(dir, "a.sock"), HostIDPath: idPath, Probes: fakeProbes()})
		if err != nil {
			t.Fatal(err)
		}
		data, err := s.Registry().Call(context.Background(), "server.status", nil)
		if err != nil {
			t.Fatal(err)
		}
		var st Status
		if err := json.Unmarshal(data, &st); err != nil {
			t.Fatal(err)
		}
		hostIDs, instanceIDs = append(hostIDs, st.HostID), append(instanceIDs, st.InstanceID)
	}
	if hostIDs[0] != hostIDs[1] {
		t.Errorf("host_id changed across starts: %q", hostIDs)
	}
	if instanceIDs[0] == instanceIDs[1] {
		t.Errorf("instance_id stayed %q across starts", instanceIDs[0])
	}
}

func TestHostStatus(t *testing.T) {
	ts := newTestServer(t, nil)
	_, r := ts.serve.call(t, "host.status", nil, nil)
	st := result[host.Status](t, r)
	if st.Hostname != "ws1" || st.AtelierVersion != "v0.4.0" || st.OSImageVersion != "v0.2.1" || st.HostID == "" {
		t.Errorf("host.status = %+v", st)
	}
	if want := (host.TailscaleStatus{State: "running", DNSName: "ws1.example.ts.net", Owner: owner}); st.Tailscale != want {
		t.Errorf("tailscale = %+v, want %+v", st.Tailscale, want)
	}

	_, r = ts.socket.call(t, "server.whoami", nil, nil)
	who := result[Whoami](t, r)
	if who.Host != "ws1" || who.HostID != st.HostID || who.Role != st.Role || who.You.Admission != PeerCredentials {
		t.Errorf("server.whoami = %+v", who)
	}

	_, r = ts.socket.call(t, "server.ping", nil, nil)
	if pong := result[Pong](t, r); !pong.Pong || pong.InstanceID != ts.instanceID {
		t.Errorf("server.ping = %+v", pong)
	}
}

func TestTailnetAdmission(t *testing.T) {
	ts := newTestServer(t, nil)
	tagged := peer(9, "tagged-devices")
	tagged.Node.Tags = []string{"tag:ci"}
	shared := peer(1, owner)
	shared.Node.Sharer = 7
	selfByID := peer(1, owner)
	selfByID.Node.StableID = "nWS1"
	for name, tt := range map[string]struct {
		who    tailscale.WhoIs
		header http.Header
	}{
		"another user":                    {peer(2, "intruder@example.com"), nil},
		"another user claiming the owner": {peer(2, "intruder@example.com"), spoofHeader(owner)},
		"the owner's login, another user": {peer(2, owner), nil},
		"another login, the owner's user": {peer(1, owner+".evil"), nil},
		"a tagged machine":                {tagged, spoofHeader(owner)},
		"a machine shared in":             {shared, nil},
		"this machine":                    {selfByID, nil},
	} {
		t.Run(name, func(t *testing.T) {
			ts.who.Store(&tt.who)
			code, r := ts.serve.call(t, "server.status", nil, tt.header)
			if code != http.StatusForbidden || r.Error == nil || r.Error.Data.Code != rpc.CodeRefused || r.Result != nil {
				t.Errorf("call = %d %+v, want 403 refused", code, r)
			}
			resp, _ := ts.serve.do(t, http.MethodGet, "/healthz", nil, tt.header)
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("/healthz = %d, want 403", resp.StatusCode)
			}
		})
	}

	for name, header := range map[string]http.Header{
		"the owner from another machine": nil,
		"with headers naming another":    spoofHeader("intruder@example.com"),
	} {
		t.Run(name, func(t *testing.T) {
			ts.who.Store(new(peer(1, owner)))
			code, r := ts.serve.call(t, "server.status", nil, header)
			st := result[Status](t, r)
			want := Caller{Transport: "tailnet", Admission: TailscaleOwner, Login: owner, Name: "Me", Node: "mac.example.ts.net"}
			if code != http.StatusOK || !cmp.Equal(want, st.You) {
				t.Errorf("call = %d, you = %+v; want 200, %+v", code, st.You, want)
			}
		})
	}
}

// TestTailnetRefusesThisMachine refuses a connection from an address the
// tailnet listener is bound at, without asking Tailscale, whoever it would
// say has it: a local process or sandboxed app dialing the machine's
// tailnet address.
func TestTailnetRefusesThisMachine(t *testing.T) {
	var asked atomic.Bool
	ts := newTestServer(t, func(cfg *Config, _ *Server) {
		if cfg != nil {
			cfg.LoopbackPeers = false
			cfg.WhoIs = func(context.Context, netip.Addr) (tailscale.WhoIs, error) {
				asked.Store(true)
				return peer(1, owner), nil
			}
		}
	})
	code, r := ts.serve.call(t, "server.ping", nil, nil)
	if code != http.StatusForbidden || r.Error == nil || r.Error.Data.Code != rpc.CodeRefused || !strings.Contains(r.Error.Message, "server.sock") {
		t.Errorf("call = %d %+v, want 403 refused, pointing at server.sock", code, r)
	}
	if asked.Load() {
		t.Error("asked Tailscale who this machine is")
	}
}

// TestTailnetChecksHost refuses a request whose Host isn't this machine's,
// as from a web page that rebound its own name to this machine's address,
// and one a browser sent, whatever its Host.
func TestTailnetChecksHost(t *testing.T) {
	ts := newTestServer(t, nil)
	_, port, _ := net.SplitHostPort(ts.serve.addr)
	for host, want := range map[string]int{
		"127.0.0.1:" + port:           http.StatusOK,
		"127.0.0.1":                   http.StatusOK,
		"ws1.example.ts.net:" + port:  http.StatusOK,
		"WS1.example.ts.net.:" + port: http.StatusOK,
		"ws1:" + port:                 http.StatusOK,
		"ws1.example.ts.net":          http.StatusOK,
		"evil.example:" + port:        http.StatusMisdirectedRequest,
		"evil.example":                http.StatusMisdirectedRequest,
		"ws2.example.ts.net:" + port:  http.StatusMisdirectedRequest,
		"ws1.example.ts.net:1":        http.StatusMisdirectedRequest,
		"100.64.0.9:" + port:          http.StatusMisdirectedRequest,
		"[::1]:" + port:               http.StatusMisdirectedRequest,
	} {
		t.Run(host, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost, "http://"+ts.serve.addr+"/rpc", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"server.ping"}`))
			if err != nil {
				t.Fatal(err)
			}
			req.Host = host
			req.Header.Set("Content-Type", "application/json")
			resp, err := ts.serve.http.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != want {
				t.Errorf("POST /rpc with Host %q = %d, want %d", host, resp.StatusCode, want)
			}
		})
	}

	// A rebinding page posts, and opens /ws, same-origin with its own name.
	evil := http.Header{"Origin": {"http://evil.example:" + port}}
	for name, tt := range map[string]struct {
		host   string
		header http.Header
		want   int
	}{
		"rebound name":                      {"evil.example:" + port, evil, http.StatusForbidden},
		"rebound name, no Origin":           {"evil.example:" + port, nil, http.StatusMisdirectedRequest},
		"this machine's name, from a page":  {"ws1.example.ts.net:" + port, http.Header{"Origin": {"http://ws1.example.ts.net:" + port}}, http.StatusForbidden},
		"this machine's name, a page fetch": {"ws1.example.ts.net:" + port, http.Header{"Sec-Fetch-Site": {"same-origin"}}, http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost, "http://"+ts.serve.addr+"/rpc", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"server.ping"}`))
			if err != nil {
				t.Fatal(err)
			}
			req.Host = tt.host
			req.Header = tt.header.Clone()
			if req.Header == nil {
				req.Header = http.Header{}
			}
			req.Header.Set("Content-Type", "application/json")
			resp, err := ts.serve.http.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != tt.want {
				t.Errorf("POST /rpc = %d, want %d", resp.StatusCode, tt.want)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			header := tt.header.Clone()
			if header == nil {
				header = http.Header{}
			}
			conn, resp, err := websocket.Dial(ctx, "ws://"+ts.serve.addr+"/ws", &websocket.DialOptions{HTTPClient: ts.serve.http, HTTPHeader: header, Host: tt.host})
			if err == nil {
				conn.CloseNow()
				t.Fatal("GET /ws succeeded")
			}
			if resp == nil || resp.StatusCode != tt.want {
				t.Errorf("GET /ws = %v, %v; want %d", resp, err, tt.want)
			}
		})
	}
}

// TestTailnetBusy turns a caller away to try again while as many others
// are being identified as the server allows.
func TestTailnetBusy(t *testing.T) {
	ts := newTestServer(t, nil)
	for range maxIdentifying {
		ts.identifying <- struct{}{}
	}
	resp, body := ts.serve.do(t, http.MethodGet, "/healthz", nil, nil)
	if resp.StatusCode != http.StatusServiceUnavailable || !resp.Close || !strings.Contains(string(body), "busy") {
		t.Errorf("/healthz = %d (close %v) %s, want 503, closing the connection", resp.StatusCode, resp.Close, body)
	}
	for range maxIdentifying {
		<-ts.identifying
	}
	if resp, _ := ts.serve.do(t, http.MethodGet, "/healthz", nil, nil); resp.StatusCode != http.StatusOK {
		t.Errorf("/healthz once the others are done = %d, want 200", resp.StatusCode)
	}
}

func TestTailnetWhoIsFails(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	ts := newTestServer(t, func(cfg *Config, _ *Server) {
		if cfg != nil {
			cfg.WhoIs = func(context.Context, netip.Addr) (tailscale.WhoIs, error) {
				if fail.Load() {
					return tailscale.WhoIs{}, errors.New("no match for IP")
				}
				return peer(1, owner), nil
			}
		}
	})
	// Keep the connection, to see the refusal close it.
	c := newClient("tcp", ts.serve.addr)
	c.http.Transport.(*http.Transport).DisableKeepAlives = false
	resp, body := c.do(t, http.MethodGet, "/healthz", nil, nil)
	if resp.StatusCode != http.StatusServiceUnavailable || !resp.Close || !strings.Contains(string(body), "no match for IP") {
		t.Errorf("/healthz = %d (close %v) %s, want 503, closing the connection", resp.StatusCode, resp.Close, body)
	}
	fail.Store(false)
	if resp, _ := c.do(t, http.MethodGet, "/healthz", nil, nil); resp.StatusCode != http.StatusOK {
		t.Errorf("/healthz on a new connection = %d, want 200", resp.StatusCode)
	}
}

// TestTailnetListenerFollowsTailscale binds the tailnet listener once
// Tailscale comes up, and closes it when Tailscale goes away.
func TestTailnetListenerFollowsTailscale(t *testing.T) {
	defer func(d time.Duration) { tailnetWatch = d }(tailnetWatch)
	tailnetWatch = 10 * time.Millisecond
	var up atomic.Bool
	ts := newTestServer(t, func(cfg *Config, _ *Server) {
		if cfg != nil {
			cfg.TailnetAddrs = func(ctx context.Context) ([]netip.Addr, error) {
				if !up.Load() {
					return nil, fmt.Errorf("%w: Tailscale's state is %q", host.ErrOffTailnet, "Stopped")
				}
				return loopbackTailnet(ctx)
			}
		}
	})
	status := func() ListenerInfo {
		t.Helper()
		_, r := ts.socket.call(t, "server.status", nil, nil)
		return result[Status](t, r).Listeners[1]
	}
	if l := status(); len(l.Addresses) != 0 || !strings.Contains(l.Problem, "Stopped") {
		t.Errorf("off the tailnet, the listener = %+v; want no addresses and why", l)
	}

	up.Store(true)
	addrs := waitTailnet(t, ts.Server, bound(1))
	if _, problem, _ := ts.tailnetState(); len(addrs) != 1 || problem != "" {
		t.Fatalf("once Tailscale is up, the listener is at %q (%s); want one address", addrs, problem)
	}
	if l := status(); !cmp.Equal(l.Addresses, addrs) || l.Problem != "" {
		t.Errorf("server.status lists the listener as %+v, want it at %q", l, addrs)
	}
	if code, r := newClient("tcp", addrs[0]).call(t, "server.ping", nil, nil); code != http.StatusOK {
		t.Errorf("server.ping = %d %+v", code, r.Error)
	}

	up.Store(false)
	if addrs := waitTailnet(t, ts.Server, bound(0)); len(addrs) != 0 {
		t.Errorf("once Tailscale stops, the listener is still at %q", addrs)
	}
	if conn, err := net.DialTimeout("tcp", addrs[0], time.Second); err == nil {
		conn.Close()
		t.Error("the tailnet listener still accepts connections off the tailnet")
	}
}

// TestTailnetListenerKeepsGoing binds what it can, and keeps the listener
// as it is when Tailscale can't be read, warning, rather than counting it
// as a problem.
func TestTailnetListenerKeepsGoing(t *testing.T) {
	defer func(d time.Duration) { tailnetWatch = d }(tailnetWatch)
	tailnetWatch = 10 * time.Millisecond
	var broken atomic.Bool
	ts := newTestServer(t, func(cfg *Config, _ *Server) {
		if cfg != nil {
			cfg.TailnetAddrs = func(context.Context) ([]netip.Addr, error) {
				if broken.Load() {
					return nil, errors.New("tailscale hung")
				}
				// 192.0.2.1 is no address of this machine's.
				return []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("192.0.2.1")}, nil
			}
		}
	})
	addrs, problem, _ := ts.tailnetState()
	if len(addrs) != 1 || !strings.Contains(problem, "192.0.2.1") {
		t.Errorf("the listener is at %q (%s); want 127.0.0.1, and why not 192.0.2.1", addrs, problem)
	}
	broken.Store(true)
	addrs = waitTailnet(t, ts.Server, func(_ []string, _, warning string) bool { return warning != "" })
	_, problem, warning := ts.tailnetState()
	if len(addrs) != 1 || !strings.Contains(warning, "tailscale hung") || !strings.Contains(problem, "192.0.2.1") || strings.Contains(problem, "hung") {
		t.Errorf("with Tailscale unreadable, the listener is at %q (problem %q, warning %q); want it left at 127.0.0.1, warning why", addrs, problem, warning)
	}
	broken.Store(false)
	waitTailnet(t, ts.Server, func(_ []string, _, warning string) bool { return warning == "" })
	if _, _, warning := ts.tailnetState(); warning != "" {
		t.Errorf("once Tailscale answers, the warning stays: %s", warning)
	}
}

// TestTailnetListenerRebinds binds an address again when serving it stops
// on its own.
func TestTailnetListenerRebinds(t *testing.T) {
	defer func(d time.Duration) { tailnetWatch = d }(tailnetWatch)
	tailnetWatch = 10 * time.Millisecond
	ts := newTestServer(t, nil)
	ts.tailnet.mu.Lock()
	old := ts.tailnet.bound[netip.MustParseAddr("127.0.0.1")]
	ts.tailnet.mu.Unlock()
	old.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		ts.tailnet.mu.Lock()
		ln := ts.tailnet.bound[netip.MustParseAddr("127.0.0.1")]
		ts.tailnet.mu.Unlock()
		if ln != nil && ln != old {
			if code, r := newClient("tcp", ln.Addr().String()).call(t, "server.ping", nil, nil); code != http.StatusOK {
				t.Errorf("server.ping once bound again = %d %+v", code, r.Error)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the tailnet listener wasn't bound again")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestRPCRefusesCrossSite refuses on server.sock what a browser could send
// on a web page's behalf; the tailnet listener refuses anything a browser
// sends (see TestTailnetChecksHost).
func TestRPCRefusesCrossSite(t *testing.T) {
	ts := newTestServer(t, nil)
	for name, tt := range map[string]struct {
		header http.Header
		status int
		code   rpc.ErrorCode
	}{
		"no content type":    {http.Header{"Content-Type": nil}, http.StatusUnsupportedMediaType, rpc.CodeBadRequest},
		"form":               {http.Header{"Content-Type": {"application/x-www-form-urlencoded"}}, http.StatusUnsupportedMediaType, rpc.CodeBadRequest},
		"text":               {http.Header{"Content-Type": {"text/plain"}}, http.StatusUnsupportedMediaType, rpc.CodeBadRequest},
		"cross-site fetch":   {http.Header{"Sec-Fetch-Site": {"cross-site"}}, http.StatusForbidden, rpc.CodeRefused},
		"same-site fetch":    {http.Header{"Sec-Fetch-Site": {"same-site"}}, http.StatusForbidden, rpc.CodeRefused},
		"other origin":       {http.Header{"Origin": {"https://evil.example.com"}}, http.StatusForbidden, rpc.CodeRefused},
		"null origin":        {http.Header{"Origin": {"null"}}, http.StatusForbidden, rpc.CodeRefused},
		"json with charset":  {http.Header{"Content-Type": {"application/json; charset=utf-8"}}, http.StatusOK, ""},
		"same origin":        {http.Header{"Origin": {"http://atelier"}, "Sec-Fetch-Site": {"same-origin"}}, http.StatusOK, ""},
		"typed in by a user": {http.Header{"Sec-Fetch-Site": {"none"}}, http.StatusOK, ""},
	} {
		t.Run(name, func(t *testing.T) {
			code, r := ts.socket.call(t, "server.ping", nil, tt.header)
			switch {
			case code != tt.status:
				t.Errorf("status = %d, want %d: %+v", code, tt.status, r.Error)
			case tt.code == "" && r.Error != nil:
				t.Errorf("call failed: %+v", r.Error)
			case tt.code != "" && (r.Error == nil || r.Error.Data.Code != tt.code):
				t.Errorf("error = %+v, want %s", r.Error, tt.code)
			}
		})
	}
}

func TestDiscoveryAndDispatch(t *testing.T) {
	for _, tt := range []struct {
		name             string
		peer, ws         bool
		events, provider string // expected unavailable_reason
	}{
		{"local POST", false, false, "websocket_required", "websocket_required"},
		{"peer POST", true, false, "websocket_required", "local_only"},
		{"local WebSocket", false, true, "", ""},
		{"peer WebSocket", true, true, "", "local_only"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			ts := newTestServer(t, func(_ *Config, s *Server) {
				if s != nil {
					rpc.Register(s.Registry(), rpc.Spec{Name: "test.restricted", Summary: "Count calls.", Safety: rpc.Mutating, LocalOnly: true, WebSocketOnly: true},
						func(context.Context, struct{}) (int32, error) { return calls.Add(1), nil })
				}
			})
			c := ts.socket
			if tt.peer {
				c = ts.serve
			}
			call := func(method string, params any) rpc.Response {
				_, r := c.call(t, method, params, nil)
				return r
			}
			if tt.ws {
				call = dialEvents(t, c, nil).call
			}
			all := call("help.all", nil)
			catalog := result[rpc.Catalog](t, all)
			var markdown string
			if !tt.ws {
				_, body := c.do(t, http.MethodGet, "/api/help", nil, nil)
				if !bytes.Equal(bytes.TrimSpace(body), all.Result) {
					t.Error("/api/help differs from POST help.all")
				}
				_, body = c.do(t, http.MethodGet, "/llms.txt", nil, nil)
				markdown = string(body)
				if markdown != rpc.RenderMarkdown(catalog) || !strings.Contains(markdown, "atelier events") {
					t.Error("/llms.txt should render POST help.all and suggest atelier events")
				}
			}
			for _, method := range []struct {
				name, access, transports, reason string
				params                           any
			}{
				{"server.ping", "admitted", "post, websocket", "", nil},
				{"events.subscribe", "admitted", "websocket", tt.events, SubscribeParams{Topics: []string{"test.*"}}},
				{"test.restricted", "local_only", "websocket", tt.provider, nil},
				{"provider.register", "local_only", "websocket", tt.provider, json.RawMessage(macParams)},
				{"provider.unregister", "local_only", "websocket", tt.provider, UnregisterParams{Namespace: "mac"}},
			} {
				doc := result[rpc.MethodDoc](t, call("help.method", rpc.HelpMethodParams{Method: method.name}))
				i := slices.IndexFunc(catalog.Methods, func(m rpc.MethodDoc) bool { return m.Name == method.name })
				if i < 0 || !cmp.Equal(catalog.Methods[i], doc) {
					t.Errorf("help.all and help.method disagree for %s", method.name)
				}
				if doc.Access != method.access || strings.Join(doc.Transports, ", ") != method.transports || doc.UnavailableReason != method.reason || doc.Available != (method.reason == "") {
					t.Errorf("discovery of %s = %+v", method.name, doc)
				}
				if !tt.ws {
					_, rest, ok := strings.Cut(markdown, "\n### "+method.name+"\n")
					if !ok {
						t.Fatalf("/llms.txt lacks a section for %s", method.name)
					}
					section, _, _ := strings.Cut(rest, "\n### ")
					available := "- Available: true"
					if method.reason != "" {
						available = "- Available: false (`" + method.reason + "`)"
					}
					for _, line := range []string{
						"- Access: `" + method.access + "`",
						"- Transports: " + method.transports,
						available,
					} {
						if !strings.Contains(section, "\n"+line+"\n") {
							t.Errorf("/llms.txt section for %s lacks %q", method.name, line)
						}
					}
				}
				r := call(method.name, method.params)
				switch method.reason {
				case "local_only":
					wantCode(t, method.name, r, rpc.CodeRefused)
				case "websocket_required":
					wantCode(t, method.name, r, rpc.CodeNotSupported)
				case "":
					if r.Error != nil {
						t.Errorf("%s failed: %v", method.name, r.Error)
					}
				}
			}
			var wantCalls int32
			if !tt.peer && tt.ws {
				wantCalls = 1
			}
			if n := calls.Load(); n != wantCalls {
				t.Errorf("restricted handler ran %d times, want %d", n, wantCalls)
			}
		})
	}
}

func TestCapabilityProbes(t *testing.T) {
	var live atomic.Bool
	ts := newTestServer(t, func(_ *Config, s *Server) {
		if s == nil {
			return
		}
		s.AddCapability("widgets", func(context.Context) bool { return live.Load() })
		rpc.Register(s.Registry(), rpc.Spec{Name: "widgets.count", Summary: "Count widgets.", Safety: rpc.ReadOnly, Capability: "widgets"},
			func(context.Context, struct{}) (int, error) { return 3, nil })
	})
	check := func(want bool) {
		t.Helper()
		_, r := ts.socket.call(t, "widgets.count", nil, nil)
		if got := r.Error == nil; got != want {
			t.Errorf("widgets.count succeeded = %v, want %v: %+v", got, want, r.Error)
		}
		if !want && (r.Error == nil || r.Error.Data.Code != rpc.CodeNotSupported) {
			t.Errorf("widgets.count error = %+v, want not_supported", r.Error)
		}
		_, r = ts.socket.call(t, "server.status", nil, nil)
		if got := slices.Contains(result[Status](t, r).Capabilities, "widgets"); got != want {
			t.Errorf("server.status lists widgets = %v, want %v", got, want)
		}
		_, r = ts.socket.call(t, "server.whoami", nil, nil)
		if got := slices.Contains(result[Whoami](t, r).Capabilities, "widgets"); got != want {
			t.Errorf("server.whoami lists widgets = %v, want %v", got, want)
		}
		_, r = ts.socket.call(t, "help.method", map[string]string{"method": "widgets.count"}, nil)
		doc := result[rpc.MethodDoc](t, r)
		reason := ""
		if !want {
			reason = "capability_unavailable"
		}
		if doc.Available != want || doc.UnavailableReason != reason {
			t.Errorf("help.method says available = %v, reason = %q, want %v, %q", doc.Available, doc.UnavailableReason, want, reason)
		}
	}
	check(false)
	live.Store(true)
	check(true)
	live.Store(false)
	check(false)
}

func TestShutdownCancelsCalls(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	ts := newTestServer(t, func(_ *Config, s *Server) {
		if s == nil {
			return
		}
		rpc.Register(s.Registry(), rpc.Spec{Name: "test.block", Summary: "Block until canceled.", Safety: rpc.ReadOnly},
			func(ctx context.Context, _ struct{}) (struct{}, error) {
				close(started)
				<-ctx.Done()
				close(canceled)
				return struct{}{}, ctx.Err()
			})
	})
	go func() {
		req, _ := http.NewRequest(http.MethodPost, "http://atelier/rpc", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"test.block"}`))
		req.Header.Set("Content-Type", "application/json")
		if resp, err := ts.socket.http.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := ts.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown = %v, want nil", err)
	}
	select {
	case <-canceled:
	default:
		t.Error("the call in flight wasn't canceled")
	}
	if ts.Context().Err() == nil {
		t.Error("Context() isn't canceled after Shutdown")
	}
}

func TestTailnetOwnerUnresolvable(t *testing.T) {
	for name, status := range map[string]func(context.Context) (tailscale.Status, error){
		"failing": func(context.Context) (tailscale.Status, error) {
			return tailscale.Status{}, errors.New("tailscaled isn't running")
		},
		"stopped": func(ctx context.Context) (tailscale.Status, error) {
			st, err := fakeProbes().Tailscale(ctx)
			st.BackendState = "Stopped"
			return st, err
		},
	} {
		t.Run(name, func(t *testing.T) {
			ts := newTestServer(t, func(cfg *Config, _ *Server) {
				if cfg != nil {
					cfg.Probes.Tailscale = status
				}
			})
			code, r := ts.serve.call(t, "server.ping", nil, nil)
			if code != http.StatusServiceUnavailable || r.Error == nil || r.Error.Data.Code != rpc.CodeUnavailable {
				t.Errorf("call = %d %+v, want 503 unavailable", code, r)
			}
		})
	}
}

func TestServerSockIgnoresTailscaleHeaders(t *testing.T) {
	ts := newTestServer(t, nil)
	_, r := ts.socket.call(t, "server.status", nil, spoofHeader(owner))
	you := result[Status](t, r).You
	if you.Login != "" || you.Name != "" || you.Transport != "unix" || you.UID == nil || *you.UID != os.Getuid() {
		t.Errorf("you = %+v, want the peer's uid and no tailnet identity", you)
	}
}

func TestServerSockRejectsOtherUsers(t *testing.T) {
	ts := newTestServer(t, func(_ *Config, s *Server) {
		if s != nil {
			s.uid = os.Getuid() + 1 // as if the test ran as another user
		}
	})
	code, r := ts.socket.call(t, "server.ping", nil, spoofHeader(owner))
	if code != http.StatusForbidden || r.Error == nil || r.Error.Data.Code != rpc.CodeRefused {
		t.Errorf("call = %d %+v, want 403 refused", code, r)
	}
}

func TestSocketModes(t *testing.T) {
	dir := testutil.SocketDir(t)
	run := filepath.Join(dir, "run") // created by the server
	// A permissive umask mustn't leave the socket open, even briefly.
	umask := syscall.Umask(0)
	defer syscall.Umask(umask)
	s, err := New(Config{SocketPath: filepath.Join(run, "server.sock"), TailnetPort: "0", HostIDPath: filepath.Join(dir, "host_id"), Probes: fakeProbes(), TailnetAddrs: loopbackTailnet})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	path := s.Listeners()[0].Path
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Type() != fs.ModeSocket || info.Mode().Perm() != 0o600 {
		t.Errorf("%s mode = %v, want a 0600 socket", path, info.Mode())
	}
	info, err = os.Stat(run)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Errorf("socket directory mode = %o, want 700", perm)
	}
}

func TestSocketInSharedDir(t *testing.T) {
	dir := testutil.SocketDir(t)
	if err := os.Chmod(dir, 0o777|fs.ModeSticky); err != nil {
		t.Fatal(err)
	}
	ln, err := listenUnix(filepath.Join(dir, "server.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&fs.ModeSticky == 0 || info.Mode().Perm() != 0o777 {
		t.Errorf("shared directory mode = %v, want it left alone", info.Mode())
	}
}

func wsDial(t *testing.T, c *client, header http.Header) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return websocket.Dial(ctx, "ws://"+c.host()+"/ws", &websocket.DialOptions{HTTPClient: c.http, HTTPHeader: header})
}

func wsCall(t *testing.T, conn *websocket.Conn, req string) rpc.Response {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, []byte(req)); err != nil {
		t.Fatal(err)
	}
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var r rpc.Response
	if err := json.Unmarshal(data, &r); err != nil {
		t.Fatalf("decoding %q: %v", data, err)
	}
	return r
}

func TestRequestParams(t *testing.T) {
	ts := newTestServer(t, nil)
	conn, _, err := wsDial(t, ts.socket, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()

	type params struct {
		Rows []map[string]*int `json:"rows"`
		Raw  json.RawMessage   `json:"raw"`
	}
	var calls atomic.Int32
	rpc.Register(ts.Registry(), rpc.Spec{Name: "test.save", Summary: "Save rows.", Safety: rpc.Mutating},
		func(_ context.Context, p params) (params, error) {
			calls.Add(1)
			return p, nil
		})

	for _, transport := range []string{"http", "ws"} {
		t.Run(transport, func(t *testing.T) {
			call := func(method, params string) rpc.Response {
				t.Helper()
				if transport == "http" {
					return wait(t, asyncCall(ts.socket, method, params, nil))
				}
				return wsCall(t, conn, `{"jsonrpc":"2.0","id":1,"method":"`+method+`","params":`+params+`}`)
			}
			before := calls.Load()
			for _, tc := range []struct{ method, params, field string }{
				{"job.list", `{"state":null}`, "state"},
				{"job.list", `{"state":"failed","state":"running"}`, "state"},
				{"job.list", `{"State":"running"}`, "State"},
				{"test.save", `{"rows":[{},{"x":null,"\u0078":1}],"raw":{}}`, "rows[1].x"},
				{"test.save", `{"rows":[],"raw":{"data":[{"x":1,"x":2}]}}`, "raw.data[0].x"},
			} {
				r := call(tc.method, tc.params)
				if string(r.ID) != "1" || r.Error == nil || r.Error.Code != -32602 || r.Error.Data.Code != rpc.CodeBadRequest || r.Error.Data.Field != tc.field {
					t.Errorf("%s %s = id %s, %s, %v, want bad_request at %s", tc.method, tc.params, r.ID, r.Result, r.Error, tc.field)
				}
			}
			if calls.Load() != before {
				t.Error("invalid params reached the handler")
			}
			for _, body := range []string{`{}`, `{"state":"running"}`} {
				if r := call("job.list", body); r.Error != nil {
					t.Errorf("job.list %s: %v", body, r.Error)
				}
			}
			const valid = `{"rows":[{"x":null},{"x":1}],"raw":null}`
			if r := call("test.save", valid); r.Error != nil || string(r.Result) != valid {
				t.Errorf("test.save = %s, %v", r.Result, r.Error)
			}
		})
	}
}

func TestWebSocket(t *testing.T) {
	ts := newTestServer(t, nil)
	for name, tt := range map[string]struct {
		c      *client
		header http.Header
		want   Admission
	}{
		"server.sock": {ts.socket, spoofHeader("spoofed@example.com"), PeerCredentials},
		"tailnet":     {ts.serve, nil, TailscaleOwner},
	} {
		t.Run(name, func(t *testing.T) {
			conn, _, err := wsDial(t, tt.c, tt.header)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close(websocket.StatusNormalClosure, "")

			r := wsCall(t, conn, `{"jsonrpc":"2.0","id":"a","method":"server.ping","params":{}}`)
			if string(r.ID) != `"a"` || !result[Pong](t, r).Pong {
				t.Errorf("server.ping = %+v", r)
			}
			r = wsCall(t, conn, `{"jsonrpc":"2.0","id":2,"method":"server.status"}`)
			if you := result[Status](t, r).You; you.Admission != tt.want || (tt.want == PeerCredentials && you.Login != "") {
				t.Errorf("you = %+v, want admission %s", you, tt.want)
			}
			r = wsCall(t, conn, `{"jsonrpc":"2.0","id":3,"method":"server.ping","params":{"extra":1}}`)
			if r.Error == nil || r.Error.Data.Code != rpc.CodeBadRequest || r.Error.Data.Field != "extra" {
				t.Errorf("bad params = %+v, want bad_request on extra", r)
			}
		})
	}

	t.Run("the tailnet listener refuses strangers", func(t *testing.T) {
		ts.who.Store(new(peer(2, "intruder@example.com")))
		defer ts.who.Store(new(peer(1, owner)))
		conn, resp, err := wsDial(t, ts.serve, spoofHeader(owner))
		if err == nil {
			conn.CloseNow()
			t.Fatal("dial succeeded from another user")
		}
		if resp == nil || resp.StatusCode != http.StatusForbidden {
			t.Errorf("dial response = %v, want 403", resp)
		}
	})
}

func TestWebSocketClosedOnShutdown(t *testing.T) {
	ts := newTestServer(t, nil)
	conn, _, err := wsDial(t, ts.socket, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	readErr := make(chan error, 1)
	go func() {
		_, _, err := conn.Read(ctx)
		readErr <- err
	}()
	if err := ts.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if status := websocket.CloseStatus(<-readErr); status != websocket.StatusGoingAway {
		t.Errorf("close status = %v, want going away", status)
	}
	if path := ts.Listeners()[0].Path; path == "" {
		t.Error("the first listener isn't server.sock")
	} else if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s remains after shutdown: %v", path, err)
	}
	if conn, err := net.DialTimeout("tcp", ts.serve.addr, time.Second); err == nil {
		conn.Close()
		t.Error("the tailnet listener still accepts connections after shutdown")
	}
}

// TestStartRemovesOldServeSocket removes the serve.sock an older server left
// beside server.sock.
func TestStartRemovesOldServeSocket(t *testing.T) {
	dir := testutil.SocketDir(t)
	old := filepath.Join(dir, "run", "serve.sock")
	if err := os.MkdirAll(filepath.Dir(old), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", old)
	if err != nil {
		t.Fatal(err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	ln.Close()
	newTestServer(t, func(cfg *Config, _ *Server) {
		if cfg != nil {
			cfg.SocketPath = filepath.Join(dir, "run", "server.sock")
		}
	})
	if _, err := os.Lstat(old); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("serve.sock remains: %v", err)
	}
}

func TestShutdownWithStalledWebSocket(t *testing.T) {
	ts := newTestServer(t, nil)
	conn, _, err := wsDial(t, ts.socket, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()

	// Flood calls without reading a response, until the server stops
	// reading them.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sent := make(chan struct{}, 1)
	flooded := make(chan struct{})
	go func() {
		defer close(flooded)
		req := []byte(`{"jsonrpc":"2.0","id":1,"method":"help.all"}`)
		for {
			if err := conn.Write(ctx, websocket.MessageText, req); err != nil {
				return
			}
			select {
			case sent <- struct{}{}:
			default:
			}
		}
	}()
	// Wait until writes stall for a while or 2000 have gone through.
	for n := 0; n < 2000; n++ {
		select {
		case <-sent:
			continue
		case <-time.After(200 * time.Millisecond):
		}
		break
	}

	start := time.Now()
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelShutdown()
	if err := ts.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("Shutdown took %v", elapsed)
	}
	conn.CloseNow()
	<-flooded
}

func TestWebSocketSendAfterDisconnect(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	c := &wsConn{out: make(chan wsMessage, 1), ctx: ctx, cancel: cancel}
	if !c.send([]byte("queued")) {
		t.Fatal("send failed on a live connection")
	}
	cancel()
	for range 3 {
		if c.send([]byte("late")) {
			t.Error("send succeeded after the connection ended")
		}
	}
}

func TestStaleSocket(t *testing.T) {
	dir := testutil.SocketDir(t)
	path := filepath.Join(dir, "server.sock")

	// A socket left by a server that died.
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	ln.SetUnlinkOnClose(false)
	ln.Close()
	fresh, err := listenUnix(path)
	if err != nil {
		t.Fatalf("listening over a stale socket: %v", err)
	}

	// A socket a server still listens on.
	if _, err := listenUnix(path); err == nil || !strings.Contains(err.Error(), "already listening") {
		t.Errorf("listening over a live socket = %v, want an error", err)
	}
	fresh.Close()

	// Anything else.
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := listenUnix(path); err == nil || !strings.Contains(err.Error(), "isn't a socket") {
		t.Errorf("listening over a file = %v, want an error", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("the file was removed: %v", err)
	}
}

func TestStartFailsCleanly(t *testing.T) {
	dir := testutil.SocketDir(t)
	socket := filepath.Join(dir, "server.sock")
	if err := os.WriteFile(socket, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{SocketPath: socket, TailnetPort: "0", HostIDPath: filepath.Join(dir, "host_id"), Probes: fakeProbes(), TailnetAddrs: loopbackTailnet})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err == nil {
		t.Fatal("Start succeeded with server.sock blocked")
	}
	if addrs, _, _ := s.tailnetState(); len(addrs) != 0 {
		t.Errorf("the tailnet listener is at %q after a failed start", addrs)
	}
}

func TestBackgroundWork(t *testing.T) {
	dir := testutil.SocketDir(t)
	s, err := New(Config{SocketPath: filepath.Join(dir, "server.sock"), TailnetPort: "0", HostIDPath: filepath.Join(dir, "host_id"), Probes: fakeProbes(), TailnetAddrs: loopbackTailnet})
	if err != nil {
		t.Fatal(err)
	}
	// Work added before Start waits for it.
	started, stopped := make(chan struct{}), make(chan struct{})
	s.Go(func(ctx context.Context) {
		close(started)
		<-ctx.Done()
		close(stopped)
	})
	select {
	case <-started:
		t.Fatal("background work ran before Start")
	case <-time.After(20 * time.Millisecond):
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("background work didn't run after Start")
	}

	// Shutdown stops it and waits for it.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stopped:
	default:
		t.Error("Shutdown returned before the background work did")
	}

	// Work added once Shutdown has begun never runs.
	ran := make(chan struct{})
	s.Go(func(context.Context) { close(ran) })
	select {
	case <-ran:
		t.Error("background work ran after Shutdown")
	case <-time.After(20 * time.Millisecond):
	}
}

func TestRunFailingToStart(t *testing.T) {
	dir := testutil.SocketDir(t)
	socket := filepath.Join(dir, "server.sock")
	if err := os.WriteFile(socket, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{SocketPath: socket, TailnetPort: "0", HostIDPath: filepath.Join(dir, "host_id"), Probes: fakeProbes(), TailnetAddrs: loopbackTailnet})
	if err != nil {
		t.Fatal(err)
	}
	ran := make(chan struct{})
	s.Go(func(context.Context) { close(ran) })
	if err := s.Run(context.Background()); err == nil {
		t.Fatal("Run succeeded with server.sock blocked")
	}
	if s.Context().Err() == nil {
		t.Error("the server's lifetime outlived a failed Run")
	}
	select {
	case <-ran:
		t.Error("background work ran though the server never started")
	case <-time.After(20 * time.Millisecond):
	}
}

// TestCapabilityProbesRunAtOnce lists the capabilities in as long as the
// slowest probe takes, not their sum, and leaves out one that doesn't
// answer in time.
func TestCapabilityProbesRunAtOnce(t *testing.T) {
	defer func(wait time.Duration) { probeWait = wait }(probeWait)
	probeWait = time.Second
	stuck := make(chan struct{})
	defer close(stuck)
	ts := newTestServer(t, func(_ *Config, s *Server) {
		if s == nil {
			return
		}
		for _, name := range []string{"slow1", "slow2", "slow3"} {
			s.AddCapability(name, func(context.Context) bool { time.Sleep(300 * time.Millisecond); return true })
		}
		s.AddCapability("stuck", func(context.Context) bool { <-stuck; return true })
	})
	start := time.Now()
	_, r := ts.socket.call(t, "server.status", nil, nil)
	caps := result[Status](t, r).Capabilities
	if took := time.Since(start); took > 900*time.Millisecond+probeWait {
		t.Errorf("server.status took %v", took)
	}
	for _, name := range []string{"slow1", "slow2", "slow3"} {
		if !slices.Contains(caps, name) {
			t.Errorf("capabilities %v, want %s", caps, name)
		}
	}
	if slices.Contains(caps, "stuck") {
		t.Errorf("capabilities %v list a probe that never answered", caps)
	}
}

func TestHistorySingleWriter(t *testing.T) {
	dir := testutil.SocketDir(t)
	open := func(socket string) *Server {
		s, err := New(Config{SocketPath: filepath.Join(dir, socket), HostIDPath: filepath.Join(dir, "host_id"), LocalOnly: true, Probes: fakeProbes()})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Shutdown(context.Background()) })
		return s
	}
	first := open("one.sock")
	if err := first.Start(); err != nil {
		t.Fatal(err)
	}
	second := open("two.sock")
	if err := second.Start(); err == nil || !strings.Contains(err.Error(), "job history") {
		t.Fatalf("second server: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "two.sock")); !os.IsNotExist(err) {
		t.Fatal("failed start left a socket")
	}
	if err := first.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := second.Start(); err != nil {
		t.Fatal(err)
	}
}
