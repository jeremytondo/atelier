package t3_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/integrations/t3"
)

const token = "t3s_c2VjcmV0LXRva2Vu.c2ln"

// fakeT3 is a T3 Code server: its environment descriptor and an MCP
// endpoint answering t3_project_list.
type fakeT3 struct {
	t *testing.T
	// sse answers requests as server-sent events rather than JSON.
	sse bool
	// tool, when set, answers tools/call with this result.
	tool string

	mu       sync.Mutex
	requests []string // method, and JSON-RPC method or path
	deleted  bool
}

func (f *fakeT3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/.well-known/t3/environment":
		f.requests = append(f.requests, "GET descriptor")
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"environmentId":"2d7e9a1c-5b3f-4e8d-a6c4-1f0b9e8d7c6a","label":"ws1","platform":{"os":"linux","arch":"x64","machine":"desktop"},"serverVersion":"0.1.14","orchestrationProtocolVersion":2,"capabilities":{"repositoryIdentity":true}}`)
		return
	case "/elsewhere":
		f.requests = append(f.requests, "GET elsewhere")
		return
	case "/mcp":
	default:
		http.NotFound(w, r)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+token {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodDelete {
		if r.Header.Get("Mcp-Session-Id") != "sess-1" {
			f.t.Errorf("DELETE with session %q", r.Header.Get("Mcp-Session-Id"))
		}
		f.deleted = true
		return
	}
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		} `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
		f.t.Errorf("bad request body: %v", err)
	}
	f.requests = append(f.requests, "POST "+msg.Method+" "+msg.Params.Name+string(msg.Params.Arguments))
	if msg.Method != "initialize" {
		if r.Header.Get("Mcp-Session-Id") != "sess-1" || r.Header.Get("Mcp-Protocol-Version") != "2025-06-18" {
			f.t.Errorf("%s with session %q, protocol %q", msg.Method, r.Header.Get("Mcp-Session-Id"), r.Header.Get("Mcp-Protocol-Version"))
		}
	}
	var result string
	switch msg.Method {
	case "initialize":
		w.Header().Set("Mcp-Session-Id", "sess-1")
		result = `{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"T3 Code","version":"0.1.14"}}`
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
		return
	case "tools/call":
		result = f.tool
		if result == "" {
			result = `{"content":[{"type":"text","text":"{}"}],"structuredContent":{"projects":[{"id":"p1","title":"webapp","workspaceRoot":"/home/me/webapp","extra":{"x":1}}],"nextCursor":null}}`
		}
	default:
		f.t.Errorf("unexpected method %q", msg.Method)
	}
	reply := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":%s}`, msg.ID, result)
	if f.sse {
		w.Header().Set("Content-Type", "text/event-stream")
		// A notification first, then the answer split over two data lines.
		fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{}}\n\n")
		half := strings.Index(reply, ",") + 1
		fmt.Fprintf(w, "id: 1\ndata: %s\ndata: %s\n\n", reply[:half], reply[half:])
		return
	}
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, reply)
}

const descriptor = `{"environmentId":"2d7e9a1c-5b3f-4e8d-a6c4-1f0b9e8d7c6a","serverVersion":"0.1.14"}`

// withDescriptor answers T3's environment descriptor, and passes every
// other request to h.
func withDescriptor(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/t3/environment" {
			io.WriteString(w, descriptor)
			return
		}
		h(w, r)
	}
}

// home is a T3 data directory whose server-runtime.json points at origin,
// served by this process.
func home(t *testing.T, origin string) string {
	t.Helper()
	return homeOf(t, origin, os.Getpid())
}

// homeOf is a T3 data directory whose server-runtime.json points at
// origin, served by pid.
func homeOf(t *testing.T, origin string, pid int) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "userdata"), 0o700); err != nil {
		t.Fatal(err)
	}
	rt := fmt.Sprintf(`{"version":1,"pid":%d,"port":3773,"origin":%q,"startedAt":"2026-12-02T16:20:00.000Z","serviceManaged":true,"serverVersion":"0.1.14","ownerId":"00000000-0000-4000-8000-000000000000"}`, pid, origin)
	if err := os.WriteFile(filepath.Join(dir, "userdata", "server-runtime.json"), []byte(rt), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func tokenFile(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "t3-token")
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	os.Chmod(path, mode)
	return path
}

func start(t *testing.T, f *fakeT3) *t3.Client {
	t.Helper()
	f.t = t
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return &t3.Client{Home: home(t, srv.URL), TokenFile: tokenFile(t, token+"\n", 0o600)}
}

func TestEnvironment(t *testing.T) {
	c := start(t, &fakeT3{})
	rt, env, err := c.Environment(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rt.PID != os.Getpid() || !rt.ServiceManaged || !rt.StartedAt.Equal(time.Date(2026, 12, 2, 16, 20, 0, 0, time.UTC)) {
		t.Errorf("runtime = %+v", rt)
	}
	if env.EnvironmentID != "2d7e9a1c-5b3f-4e8d-a6c4-1f0b9e8d7c6a" || env.Label != "ws1" || env.Platform.OS != "linux" || env.Platform.Arch != "x64" || env.ServerVersion != "0.1.14" {
		t.Errorf("environment = %+v", env)
	}
}

func TestEnvironmentAbsent(t *testing.T) {
	// No data directory.
	c := &t3.Client{Home: filepath.Join(t.TempDir(), "missing")}
	if _, _, err := c.Environment(context.Background()); !errors.Is(err, t3.ErrNotInstalled) {
		t.Errorf("without T3's data directory = %v, want ErrNotInstalled", err)
	}
	// A data directory, but no server has run.
	c = &t3.Client{Home: t.TempDir()}
	if _, _, err := c.Environment(context.Background()); !errors.Is(err, t3.ErrNotRunning) {
		t.Errorf("without server-runtime.json = %v, want ErrNotRunning", err)
	}
	// A stale server-runtime.json: nothing listens.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	c = &t3.Client{Home: home(t, "http://"+addr)}
	if _, _, err := c.Environment(context.Background()); !errors.Is(err, t3.ErrNotRunning) {
		t.Errorf("with nothing listening = %v, want ErrNotRunning", err)
	}
	// Something else listens.
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "<html>") }))
	defer other.Close()
	c = &t3.Client{Home: home(t, other.URL)}
	if _, _, err := c.Environment(context.Background()); err == nil || errors.Is(err, t3.ErrNotRunning) {
		t.Errorf("with another server = %v, want a plain error", err)
	}
}

func TestCall(t *testing.T) {
	for _, sse := range []bool{false, true} {
		t.Run(fmt.Sprint("sse=", sse), func(t *testing.T) {
			f := &fakeT3{sse: sse}
			c := start(t, f)
			s, err := c.Open(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			var list t3.ProjectList
			if err := s.Call(context.Background(), t3.ToolProjectList, t3.ProjectListArgs{Limit: 100}, &list); err != nil {
				t.Fatal(err)
			}
			if len(list.Projects) != 1 || list.Projects[0].ID != "p1" || list.Projects[0].WorkspaceRoot != "/home/me/webapp" || list.NextCursor != nil {
				t.Errorf("projects = %+v", list)
			}
			s.Close(context.Background())
			f.mu.Lock()
			defer f.mu.Unlock()
			want := []string{"GET descriptor", "POST initialize ", "POST notifications/initialized ", `POST tools/call t3_project_list{"limit":100}`}
			if strings.Join(f.requests, "\n") != strings.Join(want, "\n") || !f.deleted {
				t.Errorf("requests %q (deleted %v), want %q then DELETE", f.requests, f.deleted, want)
			}
		})
	}
}

func TestCallFailures(t *testing.T) {
	for _, tc := range []struct {
		name, tool string
		check      func(error) bool
	}{
		{"tool error", `{"isError":true,"content":[{"type":"text","text":"{\"message\":\"Project p9 was not found.\"}"}]}`,
			func(err error) bool {
				var e *t3.ToolError
				return errors.As(err, &e) && e.Tool == t3.ToolProjectList && e.Message == "Project p9 was not found."
			}},
		{"no structured result", `{"content":[{"type":"text","text":"hi"}]}`,
			func(err error) bool { return err != nil && strings.Contains(err.Error(), "no structured result") }},
		{"null structured result", `{"content":[],"structuredContent": null }`,
			func(err error) bool { return err != nil && strings.Contains(err.Error(), "no structured result") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := start(t, &fakeT3{tool: tc.tool})
			s, err := c.Open(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close(context.Background())
			var list t3.ProjectList
			if err := s.Call(context.Background(), t3.ToolProjectList, t3.ProjectListArgs{}, &list); !tc.check(err) {
				t.Errorf("Call = %v", err)
			}
		})
	}

	// A JSON-RPC error.
	srv := httptest.NewServer(withDescriptor(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"bad params"}}`)
	}))
	defer srv.Close()
	c := &t3.Client{Home: home(t, srv.URL), TokenFile: tokenFile(t, token, 0o600)}
	var rerr *t3.RPCError
	if _, err := c.Open(context.Background()); !errors.As(err, &rerr) || rerr.Code != -32602 {
		t.Errorf("Open answered with an error = %v", err)
	}
}

func TestToken(t *testing.T) {
	f := &fakeT3{}
	c := start(t, f)
	dir := t.TempDir()
	link := filepath.Join(dir, "link")
	os.Symlink(c.TokenFile, link)
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, file string
		want       error
	}{
		{"unset", "", t3.ErrNoToken},
		{"missing", filepath.Join(dir, "missing"), t3.ErrNoToken},
		{"empty", tokenFile(t, "\n", 0o600), t3.ErrNoToken},
		{"two lines", tokenFile(t, token+"\nmore\n", 0o600), t3.ErrNoToken},
		{"readable by others", tokenFile(t, token, 0o644), t3.ErrTokenUnsafe},
		{"symlink", link, t3.ErrTokenUnsafe},
		{"fifo", fifo, t3.ErrTokenUnsafe},
		{"refused", tokenFile(t, "t3s_other", 0o600), t3.ErrUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &t3.Client{Home: c.Home, TokenFile: tc.file}
			if _, err := c.Open(context.Background()); !errors.Is(err, tc.want) {
				t.Errorf("Open = %v, want %v", err, tc.want)
			}
		})
	}
}

// TestNoRedirect never follows a redirect, so the token stays with T3.
func TestNoRedirect(t *testing.T) {
	f := &fakeT3{}
	f.t = t
	target := httptest.NewServer(f)
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/elsewhere", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	c := &t3.Client{Home: home(t, srv.URL), TokenFile: tokenFile(t, token, 0o600)}
	if _, err := c.Open(context.Background()); err == nil {
		t.Error("Open through a redirect succeeded")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) != 0 {
		t.Errorf("followed the redirect: %q", f.requests)
	}
}

func TestTimesOut(t *testing.T) {
	release := make(chan struct{})
	hang := func(w http.ResponseWriter, r *http.Request) {
		// Read the body, so the server notices the client hang up.
		io.Copy(io.Discard, r.Body)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(hang))
	defer srv.Close()
	defer close(release)
	c := &t3.Client{Home: home(t, srv.URL), TokenFile: tokenFile(t, token, 0o600)}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, _, err := c.Environment(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Environment past its deadline = %v", err)
	}
	// The MCP endpoint hangs, past the descriptor.
	mcp := httptest.NewServer(withDescriptor(hang))
	defer mcp.Close()
	c = &t3.Client{Home: home(t, mcp.URL), TokenFile: tokenFile(t, token, 0o600)}
	ctx, cancel = context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := c.Open(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Open past its deadline = %v", err)
	}
}

// TestTokenOnlyToT3 never sends the token where server-runtime.json points
// unless T3's environment descriptor answers there first, as when a stale
// file points at a port something else now listens on.
func TestTokenOnlyToT3(t *testing.T) {
	var mu sync.Mutex
	var auth []string
	for name, h := range map[string]http.HandlerFunc{
		"html":      func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "<html>") },
		"not found": http.NotFound,
		"not T3":    func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{"ok":true}`) },
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				if a := r.Header.Get("Authorization"); a != "" {
					auth = append(auth, r.Method+" "+r.URL.Path)
				}
				mu.Unlock()
				h(w, r)
			}))
			defer srv.Close()
			c := &t3.Client{Home: home(t, srv.URL), TokenFile: tokenFile(t, token, 0o600)}
			if s, err := c.Open(context.Background()); err == nil {
				s.Close(context.Background())
				t.Error("Open succeeded against a server that isn't T3")
			}
		})
	}
	if len(auth) != 0 {
		t.Errorf("sent the token to a server that isn't T3: %q", auth)
	}
}

// TestTokenOnlyToOwnServer never sends the token to a server that answers
// as T3 but isn't plainly the user's own: its runtime file's pid is gone or
// another user's, or another user's socket listens on its port.
func TestTokenOnlyToOwnServer(t *testing.T) {
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		pid   int
		owned func(int, *url.URL) error
	}{
		"a pid that's gone": {pid: gone.Process.Pid},
		"no pid":            {pid: 0},
		"another user's socket": {pid: os.Getpid(), owned: func(int, *url.URL) error {
			return fmt.Errorf("%w: a socket listening on port 3773 belongs to uid 0, not 1000", t3.ErrNotOwned)
		}},
	}
	// Pid 1 is usually root's, but not inside a user/pid namespace where it
	// can be ours; only use it when it plainly belongs to someone else.
	if pid1, err := os.Stat("/proc/1"); err == nil && pid1.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
		cases["another user's pid"] = struct {
			pid   int
			owned func(int, *url.URL) error
		}{pid: 1}
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := &fakeT3{}
			f.t = t
			srv := httptest.NewServer(f)
			defer srv.Close()
			c := &t3.Client{Home: homeOf(t, srv.URL, tc.pid), TokenFile: tokenFile(t, token, 0o600), Owned: tc.owned}
			if s, err := c.Open(context.Background()); !errors.Is(err, t3.ErrNotOwned) {
				if s != nil {
					s.Close(context.Background())
				}
				t.Fatalf("Open = %v, want ErrNotOwned", err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if !slices.Equal(f.requests, []string{"GET descriptor"}) {
				t.Errorf("requests %q, want only the descriptor read, without the token", f.requests)
			}
		})
	}
}

// TestCloseDeadline ends a session within the caller's deadline, and not
// at all once it has passed.
func TestCloseDeadline(t *testing.T) {
	f := &fakeT3{}
	c := start(t, f)
	s, err := c.Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.Close(ctx)
	f.mu.Lock()
	deleted := f.deleted
	f.mu.Unlock()
	if deleted {
		t.Error("Close with ctx done ended the session")
	}

	release := make(chan struct{})
	defer close(release)
	srv := httptest.NewServer(withDescriptor(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodDelete:
			io.Copy(io.Discard, r.Body)
			select {
			case <-release:
			case <-r.Context().Done():
			}
		default:
			var msg struct{ ID json.RawMessage }
			json.NewDecoder(r.Body).Decode(&msg)
			w.Header().Set("Mcp-Session-Id", "sess-1")
			if msg.ID == nil {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-06-18"}}`, msg.ID)
		}
	}))
	defer srv.Close()
	c = &t3.Client{Home: home(t, srv.URL), TokenFile: tokenFile(t, token, 0o600)}
	s, err = c.Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel = context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	begin := time.Now()
	s.Close(ctx)
	if d := time.Since(begin); d > time.Second {
		t.Errorf("Close took %s, past the caller's 50ms deadline", d)
	}
}

func TestHome(t *testing.T) {
	t.Setenv("T3CODE_HOME", "/srv/t3")
	if got := t3.Home("/home/me"); got != "/srv/t3" {
		t.Errorf("Home = %q", got)
	}
	t.Setenv("T3CODE_HOME", "relative")
	if got := t3.Home("/home/me"); got != "/home/me/.t3" {
		t.Errorf("Home with a relative T3CODE_HOME = %q", got)
	}
	// No usable home: T3 isn't installed, rather than .t3 in the CWD.
	for _, h := range []string{"", "me"} {
		got := t3.Home(h)
		if got != "" {
			t.Errorf("Home(%q) = %q, want \"\"", h, got)
		}
		c := &t3.Client{Home: got}
		if _, _, err := c.Environment(context.Background()); !errors.Is(err, t3.ErrNotInstalled) {
			t.Errorf("with no home, Environment = %v, want ErrNotInstalled", err)
		}
	}
}
