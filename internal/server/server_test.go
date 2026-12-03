package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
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
)

const owner = "me@example.com"

func fakeProbes() host.Probes {
	return host.Probes{
		Hostname: func() (string, error) { return "ws1", nil },
		VM:       func(context.Context) bool { return false },
		OSImage:  func() (string, bool) { return "v0.2.1", true },
		Tailscale: func(context.Context) (tailscale.Status, error) {
			return tailscale.Status{
				BackendState: "Running",
				Self:         &tailscale.Node{DNSName: "ws1.example.ts.net.", TailscaleIPs: []string{"100.64.0.1", "fd7a:115c:a1e0::1"}, UserID: 1},
				User:         map[string]tailscale.UserProfile{"1": {ID: 1, LoginName: owner}},
			}, nil
		},
		Version: func() string { return "v0.4.0" },
	}
}

type testServer struct {
	*Server
	dir    string
	socket *client // server.sock
	serve  *client // serve.sock
}

// newTestServer configures a server on temporary sockets with fake probes,
// letting configure adjust it before it starts.
func newTestServer(t *testing.T, configure func(*Config, *Server)) *testServer {
	t.Helper()
	dir := testutil.SocketDir(t)
	cfg := Config{
		SocketPath:      filepath.Join(dir, "run", "server.sock"),
		ServeSocketPath: filepath.Join(dir, "run", "serve.sock"),
		HostIDPath:      filepath.Join(dir, "state", "host_id"),
		Probes:          fakeProbes(),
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
	return &testServer{Server: s, dir: dir, socket: newClient(cfg.SocketPath), serve: newClient(cfg.ServeSocketPath)}
}

// client talks HTTP over a Unix socket.
type client struct {
	path string
	http *http.Client
}

func newClient(path string) *client {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "unix", path)
		},
	}
	return &client{path: path, http: &http.Client{Transport: transport}}
}

func (c *client) do(t *testing.T, method, path string, body []byte, header http.Header) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, "http://atelier"+path, bytes.NewReader(body))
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

func ownerHeader(login string) http.Header {
	return http.Header{"Tailscale-User-Login": {login}, "Tailscale-User-Name": {"Me"}}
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
		"serve.sock":  {ts.serve, ownerHeader(owner)},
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
				if wantSafety := map[bool]rpc.Safety{true: rpc.Mutating, false: rpc.ReadOnly}[m.Name == "op.cancel" || strings.HasPrefix(m.Name, "provider.")]; m.Safety != wantSafety {
					t.Errorf("%s is %s, want %s", m.Name, m.Safety, wantSafety)
				}
			}
			want := []string{"events.subscribe", "events.unsubscribe", "help.all", "help.method", "host.status", "op.cancel", "op.get", "op.list", "op.wait", "provider.register", "provider.unregister", "server.ping", "server.status", "server.whoami"}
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
	for _, field := range []string{"atelier_version", "api_revision", "api_min_revision", "host_id", "instance_id", "pid", "started_at", "capabilities", "listeners", "you"} {
		if _, ok := raw[field]; !ok {
			t.Errorf("server.status lacks %q", field)
		}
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
	if st.APIRevision != 1 || st.APIMinRevision != 1 {
		t.Errorf("api_revision = %d, api_min_revision = %d; want 1, 1", st.APIRevision, st.APIMinRevision)
	}
	if st.AtelierVersion != "v0.4.0" || st.PID != os.Getpid() || st.StartedAt.IsZero() {
		t.Errorf("atelier_version = %q, pid = %d, started_at = %v", st.AtelierVersion, st.PID, st.StartedAt)
	}
	if diff := cmp.Diff([]string{"server", "help", "host", "events", "op"}, st.Capabilities); diff != "" {
		t.Errorf("capabilities (-want +got):\n%s", diff)
	}
	wantListeners := []ListenerInfo{
		{Endpoint: "unix://" + filepath.Join(ts.dir, "run", "server.sock"), Admission: PeerCredentials, Primary: true},
		{Endpoint: "tailnet-serve://" + filepath.Join(ts.dir, "run", "serve.sock"), Admission: TailscaleOwner},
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
}

func TestInstanceIDChangesHostIDStays(t *testing.T) {
	dir := testutil.SocketDir(t)
	idPath := filepath.Join(dir, "host_id")
	var hostIDs, instanceIDs []string
	for range 2 {
		s, err := New(Config{SocketPath: filepath.Join(dir, "a.sock"), ServeSocketPath: filepath.Join(dir, "b.sock"), HostIDPath: idPath, Probes: fakeProbes()})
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
	_, r := ts.serve.call(t, "host.status", nil, ownerHeader(owner))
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

func TestServeSockAdmission(t *testing.T) {
	ts := newTestServer(t, nil)
	for name, header := range map[string]http.Header{
		"no headers":                  nil,
		"another user":                ownerHeader("intruder@example.com"),
		"only a name":                 {"Tailscale-User-Name": {"Me"}},
		"empty login":                 {"Tailscale-User-Login": {""}},
		"owner with suffix":           ownerHeader(owner + ".evil"),
		"two logins":                  {"Tailscale-User-Login": {owner, owner}},
		"owner then other":            {"Tailscale-User-Login": {owner, "intruder@example.com"}},
		"encoded other":               {"Tailscale-User-Login": {"=?utf-8?q?intruder@example.com?="}},
		"from this machine":           withHeader(ownerHeader(owner), "X-Forwarded-For", "100.64.0.1"),
		"from this machine over IPv6": withHeader(ownerHeader(owner), "X-Forwarded-For", "fd7a:115c:a1e0::1"),
		"through this machine":        withHeader(ownerHeader(owner), "X-Forwarded-For", "100.64.0.2, 100.64.0.1"),
	} {
		t.Run(name, func(t *testing.T) {
			code, r := ts.serve.call(t, "server.status", nil, header)
			if code != http.StatusForbidden || r.Error == nil || r.Error.Data.Code != rpc.CodeRefused || r.Result != nil {
				t.Errorf("call = %d %+v, want 403 refused", code, r)
			}
			resp, _ := ts.serve.do(t, http.MethodGet, "/healthz", nil, header)
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("/healthz = %d, want 403", resp.StatusCode)
			}
		})
	}

	for name, header := range map[string]http.Header{
		"owner":                    ownerHeader(owner),
		"owner from another peer":  withHeader(ownerHeader(owner), "X-Forwarded-For", "100.64.0.2"),
		"owner with encoded login": {"Tailscale-User-Login": {"=?utf-8?q?me@example.com?="}, "Tailscale-User-Name": {"Me"}},
	} {
		t.Run(name, func(t *testing.T) {
			code, r := ts.serve.call(t, "server.status", nil, header)
			st := result[Status](t, r)
			want := Caller{Transport: "tailscale_serve", Admission: TailscaleOwner, Login: owner, Name: "Me"}
			if code != http.StatusOK || !cmp.Equal(want, st.You) {
				t.Errorf("call = %d, you = %+v; want 200, %+v", code, st.You, want)
			}
		})
	}
}

func withHeader(h http.Header, key, value string) http.Header {
	h.Set(key, value)
	return h
}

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
			header := ownerHeader(owner)
			for k, v := range tt.header {
				header[k] = v
			}
			code, r := ts.serve.call(t, "server.ping", nil, header)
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
		if got := result[rpc.MethodDoc](t, r).Available; got != want {
			t.Errorf("help.method says available = %v, want %v", got, want)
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

func TestServeSockOwnerUnresolvable(t *testing.T) {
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
			code, r := ts.serve.call(t, "server.ping", nil, ownerHeader(owner))
			if code != http.StatusServiceUnavailable || r.Error == nil || r.Error.Data.Code != rpc.CodeUnavailable {
				t.Errorf("call = %d %+v, want 503 unavailable", code, r)
			}
		})
	}
}

func TestServerSockIgnoresTailscaleHeaders(t *testing.T) {
	ts := newTestServer(t, nil)
	_, r := ts.socket.call(t, "server.status", nil, ownerHeader(owner))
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
	code, r := ts.socket.call(t, "server.ping", nil, ownerHeader(owner))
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
	s, err := New(Config{SocketPath: filepath.Join(run, "server.sock"), ServeSocketPath: filepath.Join(run, "serve.sock"), HostIDPath: filepath.Join(dir, "host_id"), Probes: fakeProbes()})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	for _, l := range s.Listeners() {
		info, err := os.Lstat(l.Path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Type() != fs.ModeSocket || info.Mode().Perm() != 0o600 {
			t.Errorf("%s mode = %v, want a 0600 socket", l.Path, info.Mode())
		}
	}
	info, err := os.Stat(run)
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
	return websocket.Dial(ctx, "ws://atelier/ws", &websocket.DialOptions{HTTPClient: c.http, HTTPHeader: header})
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

func TestWebSocket(t *testing.T) {
	ts := newTestServer(t, nil)
	for name, tt := range map[string]struct {
		c      *client
		header http.Header
		want   Admission
	}{
		"server.sock": {ts.socket, ownerHeader("spoofed@example.com"), PeerCredentials},
		"serve.sock":  {ts.serve, ownerHeader(owner), TailscaleOwner},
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

	t.Run("serve.sock refuses strangers", func(t *testing.T) {
		conn, resp, err := wsDial(t, ts.serve, nil)
		if err == nil {
			conn.CloseNow()
			t.Fatal("dial succeeded without Tailscale headers")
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
	for _, l := range ts.Listeners() {
		if _, err := os.Lstat(l.Path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s remains after shutdown: %v", l.Path, err)
		}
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
	c := &wsConn{out: make(chan []byte, 1), ctx: ctx, cancel: cancel}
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
	serve := filepath.Join(dir, "serve.sock")
	if err := os.WriteFile(serve, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{SocketPath: filepath.Join(dir, "server.sock"), ServeSocketPath: serve, HostIDPath: filepath.Join(dir, "host_id"), Probes: fakeProbes()})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err == nil {
		t.Fatal("Start succeeded with serve.sock blocked")
	}
	if _, err := os.Lstat(filepath.Join(dir, "server.sock")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("server.sock remains after a failed start: %v", err)
	}
}

func TestBackgroundWork(t *testing.T) {
	dir := testutil.SocketDir(t)
	s, err := New(Config{SocketPath: filepath.Join(dir, "server.sock"), ServeSocketPath: filepath.Join(dir, "serve.sock"), HostIDPath: filepath.Join(dir, "host_id"), Probes: fakeProbes()})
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
	serve := filepath.Join(dir, "serve.sock")
	if err := os.WriteFile(serve, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{SocketPath: filepath.Join(dir, "server.sock"), ServeSocketPath: serve, HostIDPath: filepath.Join(dir, "host_id"), Probes: fakeProbes()})
	if err != nil {
		t.Fatal(err)
	}
	ran := make(chan struct{})
	s.Go(func(context.Context) { close(ran) })
	if err := s.Run(context.Background()); err == nil {
		t.Fatal("Run succeeded with serve.sock blocked")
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
