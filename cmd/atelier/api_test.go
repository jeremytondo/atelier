package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
	"github.com/jeremytondo/atelier/internal/version"
)

// startServer runs a test server, and clears the environment that picks a
// target, so only the test's flags do.
func startServer(t *testing.T) *testserver.Server {
	t.Helper()
	t.Setenv("ATELIER_SERVER", "")
	t.Setenv("ATELIER_SOCKET", "")
	return testserver.Start(t)
}

// strangerServer runs a test server on the tailnet whose every tailnet
// caller is another user's machine, so its tailnet listener refuses them.
func strangerServer(t *testing.T) *testserver.Server {
	t.Helper()
	return tailnetServer(t, 2, "them@example.com")
}

func tailnetServer(t *testing.T, userID int64, login string) *testserver.Server {
	t.Helper()
	return tailnetServerIn(t, "", userID, login)
}

func tailnetServerIn(t *testing.T, dir string, userID int64, login string) *testserver.Server {
	t.Helper()
	t.Setenv("ATELIER_SERVER", "")
	t.Setenv("ATELIER_SOCKET", "")
	return testserver.StartWith(t, testserver.Options{
		Dir: dir,
		Tailscale: func(context.Context) (tailscale.Status, error) {
			return tailscale.Status{
				BackendState: "Running",
				Self:         &tailscale.Node{ID: "nWS1", TailscaleIPs: []string{"100.64.0.1"}, UserID: 1},
				User:         map[string]tailscale.UserProfile{"1": {ID: 1, LoginName: "me@example.com"}},
			}, nil
		},
		WhoIs: func(context.Context, netip.Addr) (tailscale.WhoIs, error) {
			return tailscale.WhoIs{
				Node:        &tailscale.WhoIsNode{StableID: "nTHEM", Name: "them.example.ts.net.", User: userID},
				UserProfile: &tailscale.UserProfile{ID: userID, LoginName: login},
			}, nil
		},
	})
}

// cli runs atelier with args and stdin, returning its output and exit code.
func cli(t *testing.T, stdin string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	var out, errOut strings.Builder
	err := run(context.Background(), args, strings.NewReader(stdin), &out, &errOut)
	var exit exitError
	switch {
	case err == nil:
	case errors.As(err, &exit):
		code = exit.code
	default:
		t.Fatalf("atelier %s: unreported error %v", strings.Join(args, " "), err)
	}
	return out.String(), errOut.String(), code
}

// oneLine checks out is exactly one line of JSON and decodes it into v.
func oneLine(t *testing.T, out string, v any) {
	t.Helper()
	if strings.Count(out, "\n") != 1 || !strings.HasSuffix(out, "\n") {
		t.Fatalf("output isn't a single line: %q", out)
	}
	if err := json.Unmarshal([]byte(out), v); err != nil {
		t.Fatalf("decoding %q: %v", out, err)
	}
}

// testRole is the role a test server reports: the test probes say it is no
// VM, so it is a workstation on Linux and a mac on macOS.
func testRole() string {
	if runtime.GOOS == "darwin" {
		return "mac"
	}
	return "workstation"
}

func TestServerFlagAnywhere(t *testing.T) {
	ts := startServer(t)
	for name, tt := range map[string]struct {
		env  map[string]string
		args []string
	}{
		"-S before":             {args: []string{"--endpoint", "unix://" + ts.Socket, "whoami", "--json"}},
		"-S after":              {args: []string{"whoami", "--endpoint", "unix://" + ts.Socket, "--json"}},
		"--endpoint= before":    {args: []string{"--endpoint=" + "unix://" + ts.Socket, "--json", "whoami"}},
		"--server after --json": {args: []string{"whoami", "--json", "--endpoint", "unix://" + ts.Socket}},
		"local via socket env":  {env: map[string]string{"ATELIER_SOCKET": ts.Socket}, args: []string{"whoami", "--json"}},
	} {
		t.Run(name, func(t *testing.T) {
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			stdout, stderr, code := cli(t, "", tt.args...)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			var w server.Whoami
			oneLine(t, stdout, &w)
			if w.Host != "ws1" || w.Role != testRole() || w.HostID == "" || w.You.Admission != server.PeerCredentials {
				t.Errorf("whoami = %+v", w)
			}
		})
	}
}

func TestStatusAndWhoamiForHumans(t *testing.T) {
	const sha = "3cf51890a1b2c3d4e5f60718293a4b5c6d7e8f90"
	ts := startServer(t)
	stdout, stderr, code := cli(t, "", "status", "--verbose", "--endpoint", "unix://"+ts.Socket)
	if code != 0 {
		t.Fatalf("status: exit %d: %s", code, stderr)
	}
	for _, want := range []string{"Atelier server  v0.4.0 (reachable)\n", "API revision    11 (minimum 10, compatible)\n", "Capabilities    server, help, host, events, job\n", "unix://" + ts.Socket + " (peer_credentials)", "admitted by peer_credentials"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("status doesn't say %q:\n%s", want, stdout)
		}
	}
	if strings.Contains(stdout, "Commit") {
		t.Errorf("status without commit shouldn't print Commit row:\n%s", stdout)
	}

	for name, tt := range map[string]struct {
		info       version.Info
		wantCommit string
	}{
		"clean commit": {
			info:       version.Info{Version: "v0.4.0", Commit: sha, Dirty: false},
			wantCommit: "Commit          " + sha + "\n",
		},
		"dirty commit": {
			info:       version.Info{Version: "v0.4.0", Commit: sha, Dirty: true},
			wantCommit: "Commit          " + sha + " (dirty)\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := testserver.StartWith(t, testserver.Options{
				Build: func() version.Info { return tt.info },
			})
			out, errOut, exit := cli(t, "", "status", "--verbose", "--endpoint", "unix://"+s.Socket)
			if exit != 0 {
				t.Fatalf("status: exit %d: %s", exit, errOut)
			}
			if !strings.Contains(out, tt.wantCommit) {
				t.Errorf("status doesn't say %q:\n%s", tt.wantCommit, out)
			}
			jsonOut, errOut, exit := cli(t, "", "status", "--json", "--endpoint", "unix://"+s.Socket)
			if exit != 0 {
				t.Fatalf("status --json: exit %d: %s", exit, errOut)
			}
			var st server.Status
			oneLine(t, string(hostRow(t, jsonOut)["server"])+"\n", &st)
			if st.APIRevision != 11 || st.APIMinRevision != 10 || st.Commit != tt.info.Commit || st.Dirty != tt.info.Dirty {
				t.Errorf("status --json = %+v, want api=11/10 commit=%q dirty=%v", st, tt.info.Commit, tt.info.Dirty)
			}
		})
	}

	stdout, stderr, code = cli(t, "", "--endpoint", "unix://"+ts.Socket, "whoami")
	if code != 0 {
		t.Fatalf("whoami: exit %d: %s", code, stderr)
	}
	for _, want := range []string{"Host          ws1\n", "Role          " + testRole() + "\n"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("whoami doesn't say %q:\n%s", want, stdout)
		}
	}
}

func TestAPICallParams(t *testing.T) {
	ts := startServer(t)
	file := filepath.Join(t.TempDir(), "params.json")
	if err := os.WriteFile(file, []byte(`{"method": "server.ping"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tt := range map[string]struct {
		stdin string
		args  []string
	}{
		"inline": {args: []string{"help.method", `{"method": "server.ping"}`}},
		"@file":  {args: []string{"help.method", "@" + file}},
		"stdin":  {stdin: "{\n  \"method\": \"server.ping\"\n}\n", args: []string{"help.method", "-"}},
	} {
		t.Run(name, func(t *testing.T) {
			stdout, stderr, code := cli(t, tt.stdin, append([]string{"--endpoint", "unix://" + ts.Socket, "api", "call"}, tt.args...)...)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			var doc rpc.MethodDoc
			oneLine(t, stdout, &doc)
			if doc.Name != "server.ping" {
				t.Errorf("described %q, want server.ping", doc.Name)
			}
		})
	}
	t.Run("no params", func(t *testing.T) {
		stdout, stderr, code := cli(t, "", "--endpoint", "unix://"+ts.Socket, "api", "call", "server.ping")
		if code != 0 {
			t.Fatalf("exit %d: %s", code, stderr)
		}
		var pong server.Pong
		oneLine(t, stdout, &pong)
		if !pong.Pong || pong.InstanceID == "" {
			t.Errorf("server.ping = %+v", pong)
		}
	})
}

func TestJSONIsIndentedOnATerminal(t *testing.T) {
	ts := startServer(t)
	saved := outputIsTerminal
	t.Cleanup(func() { outputIsTerminal = saved })
	outputIsTerminal = func(any) bool { return true }

	stdout, stderr, code := cli(t, "", "--endpoint", "unix://"+ts.Socket, "api", "call", "server.ping")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if !strings.HasPrefix(stdout, "{\n  \"pong\": true,\n  \"instance_id\": ") {
		t.Errorf("output on a terminal isn't indented:\n%s", stdout)
	}
}

func TestAPIListAndDescribe(t *testing.T) {
	ts := startServer(t)
	stdout, stderr, code := cli(t, "", "--endpoint", "unix://"+ts.Socket, "api", "list", "--json")
	if code != 0 {
		t.Fatalf("api list: exit %d: %s", code, stderr)
	}
	var catalog rpc.Catalog
	oneLine(t, stdout, &catalog)
	found := map[string]rpc.MethodDoc{}
	for _, m := range catalog.Methods {
		found[m.Name] = m
	}
	if m := found["server.whoami"]; m.Safety != rpc.ReadOnly || !m.Available || m.Summary == "" {
		t.Errorf("server.whoami listed as %+v", m)
	}
	if m := found["events.subscribe"]; m.Capability != "events" || m.Available || m.UnavailableReason != "websocket_required" || !strings.Contains(m.Summary, "atelier events") {
		t.Errorf("events.subscribe listed as %+v; want unavailable over POST", m)
	}

	stdout, _, code = cli(t, "", "--endpoint", "unix://"+ts.Socket, "api", "list")
	if code != 0 || !strings.HasPrefix(stdout, "METHOD") || !strings.Contains(stdout, "server.whoami") || !strings.Contains(stdout, "websocket_required") || !strings.Contains(stdout, "atelier events") {
		t.Errorf("api list (exit %d):\n%s", code, stdout)
	}

	stdout, stderr, code = cli(t, "", "--endpoint", "unix://"+ts.Socket, "api", "describe", "server.ping")
	if code != 0 {
		t.Fatalf("api describe: exit %d: %s", code, stderr)
	}
	if !strings.HasPrefix(stdout, "### server.ping\n") || !strings.Contains(stdout, "Params schema:") {
		t.Errorf("api describe:\n%s", stdout)
	}

	stdout, stderr, code = cli(t, "", "api", "describe", "server.ping", "--json", "--endpoint", "unix://"+ts.Socket)
	if code != 0 {
		t.Fatalf("api describe --json: exit %d: %s", code, stderr)
	}
	var doc rpc.MethodDoc
	oneLine(t, stdout, &doc)
	if doc.Name != "server.ping" || doc.Params == nil {
		t.Errorf("api describe --json = %+v", doc)
	}
	t.Setenv("ATELIER_SOCKET", ts.Socket)
	stdout, stderr, code = cli(t, "", "api", "describe", "job.list")
	if code != 0 || !strings.Contains(stdout, `"enum": [`) {
		t.Errorf("api describe job.list omitted the state enum (exit %d): %s%s", code, stderr, stdout)
	}
}

func TestAPIDiscoveryByCaller(t *testing.T) {
	ts := tailnetServer(t, 1, "me@example.com")
	for _, tt := range []struct{ host, reason string }{
		{"unix://" + ts.Socket, "websocket_required"},
		{ts.Tailnet, "local_only"},
	} {
		runAPI := func(args ...string) string {
			t.Helper()
			out, stderr, code := cli(t, "", append([]string{"--endpoint", tt.host, "api"}, args...)...)
			if code != 0 {
				t.Fatalf("api %v: exit %d: %s", args, code, stderr)
			}
			return out
		}
		var catalog rpc.Catalog
		oneLine(t, runAPI("list", "--json"), &catalog)
		var doc rpc.MethodDoc
		oneLine(t, runAPI("describe", "provider.register", "--json"), &doc)
		if doc.Name != "provider.register" || doc.Available || doc.UnavailableReason != tt.reason || doc.Access != "local_only" || strings.Join(doc.Transports, ",") != "websocket" || doc.Safety != rpc.Mutating {
			t.Errorf("api describe via %s = %+v", tt.host, doc)
		}
		if !slices.ContainsFunc(catalog.Methods, func(m rpc.MethodDoc) bool { return cmp.Equal(m, doc) }) {
			t.Errorf("api list via %s doesn't match api describe", tt.host)
		}
		if out := runAPI("describe", "provider.register"); !strings.Contains(out, "Available: false (`"+tt.reason+"`)") {
			t.Errorf("api describe via %s lacks reason %s", tt.host, tt.reason)
		}
	}
}

func TestAPIDiscoveryBeforeRevision5(t *testing.T) {
	// Older servers report a live capability even for a WebSocket-only method.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpc.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		doc := `{"name":"events.subscribe","safety":"read_only","capability":"events","available":true}`
		if req.Method == "help.all" {
			doc = `{"methods":[` + doc + `]}`
		}
		json.NewEncoder(w).Encode(rpc.Response{JSONRPC: "2.0", ID: req.ID, Result: json.RawMessage(doc)})
	}))
	defer ts.Close()
	for _, args := range [][]string{{"list"}, {"describe", "events.subscribe"}} {
		out, stderr, code := cli(t, "", append([]string{"--endpoint", ts.URL, "api"}, args...)...)
		if code != 0 || !strings.Contains(out, "unknown (older server") {
			t.Errorf("api %v: exit %d: %s %s", args, code, out, stderr)
		}
	}
}

// hangingSocket is a socket that accepts connections, through its backlog,
// but never answers.
func hangingSocket(t *testing.T) string {
	t.Helper()
	path := filepath.Join(testutil.SocketDir(t), "hang.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return path
}

func TestErrorExitCodes(t *testing.T) {
	ts := startServer(t)
	stranger := strangerServer(t)
	hang := "unix://" + hangingSocket(t)
	dir := t.TempDir()
	stale := filepath.Join(testutil.SocketDir(t), "stale.sock")
	if ln, err := net.Listen("unix", stale); err != nil {
		t.Fatal(err)
	} else {
		ln.(*net.UnixListener).SetUnlinkOnClose(false)
		ln.Close()
	}
	for name, tt := range map[string]struct {
		args   []string
		code   int
		stderr string
	}{
		"unknown method":         {[]string{"--endpoint", "unix://" + ts.Socket, "api", "call", "no.such"}, 3, "atelier: not_found: unknown method \"no.such\""},
		"unknown field":          {[]string{"--endpoint", "unix://" + ts.Socket, "api", "call", "help.method", `{"name": "x"}`}, 2, "atelier: bad_request: unknown field \"name\""},
		"describe unknown":       {[]string{"--endpoint", "unix://" + ts.Socket, "api", "describe", "no.such"}, 3, "not_found"},
		"needs a WebSocket":      {[]string{"--endpoint", "unix://" + ts.Socket, "api", "call", "events.subscribe", `{"topics": ["*"]}`}, 4, "not_supported"},
		"refused on the tailnet": {[]string{"--endpoint", stranger.Tailnet, "whoami"}, 5, "atelier: refused: "},
		"call times out":         {[]string{"--endpoint", hang, "--request-timeout", "200ms", "whoami"}, 6, "atelier: timeout: unix://"},
		"no socket":              {[]string{"--endpoint", "unix://" + filepath.Join(testutil.SocketDir(t), "none.sock"), "whoami"}, 7, "is it running?"},
		"stale socket":           {[]string{"--endpoint", "unix://" + stale, "whoami"}, 7, "connection refused"},
		"invalid JSON params":    {[]string{"--endpoint", "unix://" + ts.Socket, "api", "call", "server.ping", "{nope"}, 2, "the params isn't valid JSON"},
		"params not an object":   {[]string{"--endpoint", "unix://" + ts.Socket, "api", "call", "server.ping", "[1]"}, 2, "must be a JSON object"},
		"missing params file":    {[]string{"--endpoint", "unix://" + ts.Socket, "api", "call", "server.ping", "@" + filepath.Join(dir, "none.json")}, 2, "reading params"},
		"bad server":             {[]string{"--endpoint", "two words", "whoami"}, 2, "atelier: bad_request: server \"two words\""},
		"relative unix path":     {[]string{"--endpoint", "unix://server.sock", "whoami"}, 2, "absolute path"},
		"extra argument":         {[]string{"status", "extra"}, 2, "atelier: bad_request: unknown command \"extra\""},
		"unknown flag":           {[]string{"whoami", "--nope"}, 2, "atelier: bad_request: unknown flag: --nope"},
		"unknown subcommand":     {[]string{"api", "nope"}, 2, "unknown command \"nope\" for \"atelier api\""},
		"api call needs method":  {[]string{"api", "call"}, 2, "bad_request"},
		"negative timeout":       {[]string{"--endpoint", "unix://" + ts.Socket, "--request-timeout", "-1s", "whoami"}, 2, "atelier: bad_request: --request-timeout cannot be negative"},
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			stdout, stderr, code := cli(t, "", tt.args...)
			if code != tt.code {
				t.Errorf("exit %d, want %d; stderr: %s", code, tt.code, stderr)
			}
			if !strings.Contains(stderr, tt.stderr) || strings.Count(stderr, "\n") != 1 {
				t.Errorf("stderr = %q, want one line with %q", stderr, tt.stderr)
			}
			if stdout != "" {
				t.Errorf("stdout = %q, want nothing", stdout)
			}
			if elapsed := time.Since(start); elapsed > 3*time.Second {
				t.Errorf("took %v", elapsed)
			}
		})
	}
}

func TestJSONErrors(t *testing.T) {
	ts := startServer(t)
	stdout, stderr, code := cli(t, "", "--endpoint", "unix://"+ts.Socket, "--json", "api", "call", "help.method", `{"name": "x"}`)
	if code != 2 || stdout != "" {
		t.Fatalf("exit %d, stdout %q", code, stdout)
	}
	var got struct{ Error *rpc.Error }
	oneLine(t, stderr, &got)
	if got.Error == nil || got.Error.Code != -32602 || got.Error.Data.Code != rpc.CodeBadRequest || got.Error.Data.Field != "name" {
		t.Errorf("error = %+v", got.Error)
	}

	_, stderr, code = cli(t, "", "whoami", "--json", "--endpoint", "unix:///nonexistent/server.sock")
	oneLine(t, stderr, &got)
	if code != 7 || got.Error.Data.Code != rpc.CodeUnavailable {
		t.Errorf("exit %d, error %+v", code, got.Error)
	}

	// A flag error before the subcommand is the subcommand's.
	for _, args := range [][]string{{"--json", "--nope", "whoami"}, {"--json", "--nope", "api", "list"}} {
		got.Error = nil
		stdout, stderr, code = cli(t, "", args...)
		if code != 2 || stdout != "" {
			t.Fatalf("atelier %v: exit %d, stdout %q", args, code, stdout)
		}
		oneLine(t, stderr, &got)
		if got.Error == nil || got.Error.Data.Code != rpc.CodeBadRequest || !strings.Contains(got.Error.Message, "--nope") {
			t.Errorf("atelier %v: error = %+v", args, got.Error)
		}
	}
}

// TestUnreachableTailnetHost checks a tailnet-style target that never
// answers fails within --request-timeout. 192.0.2.1 is reserved for documentation, so
// nothing answers there: connecting times out, or fails at once where the
// network reports it unreachable. A URL is used as is, so the test never
// reads Tailscale's status.
func TestUnreachableTailnetHost(t *testing.T) {
	t.Setenv("ATELIER_SERVER", "")
	for _, host := range []string{"https://192.0.2.1:8443"} {
		start := time.Now()
		_, stderr, code := cli(t, "", "--endpoint", host, "--request-timeout", "300ms", "--json", "whoami")
		if code != 6 && code != 7 {
			t.Errorf("-S %s: exit %d, want 6 (timeout) or 7 (unavailable): %s", host, code, stderr)
		}
		if !strings.Contains(stderr, "https://192.0.2.1:8443") {
			t.Errorf("-S %s: error doesn't name the endpoint: %s", host, stderr)
		}
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Errorf("-S %s: took %v with --request-timeout 300ms", host, elapsed)
		}
	}
}

func TestEventsNDJSON(t *testing.T) {
	ts := startServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pr, pw := io.Pipe()
	var stderr strings.Builder
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"events", "--endpoint", "unix://" + ts.Socket, "--topic", "host.*", "--json"}, strings.NewReader(""), pw, &stderr)
		pw.Close()
	}()

	// Publish until the subscription is live and events come through; seq
	// tells them apart. Events on other topics must be filtered out.
	stop := make(chan struct{})
	published := make(chan struct{})
	go func() {
		defer close(published)
		for i := 0; ; i++ {
			ts.Publish("job.event", map[string]int{"n": i})
			ts.Publish("host.changed", map[string]int{"n": i})
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}()
	lines := bufio.NewScanner(pr)
	for want := uint64(1); want <= 3; want++ {
		if !lines.Scan() {
			t.Fatalf("stream ended early: %v; stderr: %s", lines.Err(), stderr.String())
		}
		var ev rpc.Event
		if err := json.Unmarshal(lines.Bytes(), &ev); err != nil {
			t.Fatalf("line %q isn't JSON: %v", lines.Text(), err)
		}
		if ev.Topic != "host.changed" || ev.Seq != want || ev.SubscriptionID == "" || len(ev.Data) == 0 {
			t.Errorf("event %d = %+v", want, ev)
		}
		// Each line arrives while the stream is still running: it was flushed.
		select {
		case err := <-done:
			t.Fatalf("events ended before reading on: %v", err)
		default:
		}
	}
	close(stop)
	<-published
	cancel()
	go io.Copy(io.Discard, pr)
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("interrupted events = %v, want success", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("events didn't stop when interrupted")
	}
	if stderr.String() != "" {
		t.Errorf("--json events wrote to stderr: %q", stderr.String())
	}
}

func TestEventsErrors(t *testing.T) {
	ts := startServer(t)
	hang := "unix://" + hangingSocket(t)
	start := time.Now()
	_, stderr, code := cli(t, "", "events", "--endpoint", hang, "--request-timeout", "200ms")
	if code != 6 || time.Since(start) > 3*time.Second {
		t.Errorf("subscribing to a socket that never answers: exit %d after %v: %s", code, time.Since(start), stderr)
	}
	_, stderr, code = cli(t, "", "events", "--endpoint", "unix://"+ts.Socket, "--topic", "Not A Topic")
	if code != 2 || !strings.Contains(stderr, "bad_request") {
		t.Errorf("a bad topic: exit %d: %s", code, stderr)
	}
	_, stderr, code = cli(t, "", "events", "--endpoint", strangerServer(t).Tailnet)
	if code != 5 {
		t.Errorf("events from another user's machine: exit %d: %s", code, stderr)
	}
}

func TestEventsEndWhenServerStops(t *testing.T) {
	ts := startServer(t)
	var stdout, stderr lockedBuffer
	done := make(chan error, 1)
	go func() {
		done <- run(context.Background(), []string{"events", "--endpoint", "unix://" + ts.Socket}, strings.NewReader(""), &stdout, &stderr)
	}()
	// Shut down once the stream is up, which the notice on stderr shows.
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(stderr.String(), "Streaming * from") {
		if time.Now().After(deadline) {
			t.Fatal("events never started streaming")
		}
		time.Sleep(10 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := ts.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	var exit exitError
	if err := <-done; !errors.As(err, &exit) || exit.code != 7 {
		t.Errorf("events = %v, want exit 7 when the server shuts down", err)
	}
}

// lockedBuffer lets a test read what a running command writes.
type lockedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestExitCodeMapping(t *testing.T) {
	for code, want := range map[rpc.ErrorCode]int{
		rpc.CodeBadRequest:   2,
		rpc.CodeNotFound:     3,
		rpc.CodeNotSupported: 4,
		rpc.CodeRefused:      5,
		rpc.CodeTimeout:      6,
		rpc.CodeUnavailable:  7,
		rpc.CodeInternal:     1,
		"something_new":      1,
	} {
		if got := exitCode(code); got != want {
			t.Errorf("exitCode(%s) = %d, want %d", code, got, want)
		}
	}
}

func TestNotificationOnlyDiscovery(t *testing.T) {
	grant := filepath.Join(t.TempDir(), "fleet.json")
	mac := testserver.StartWith(t, testserver.Options{
		FleetPolicyPath: grant,
		Tailscale: func(context.Context) (tailscale.Status, error) {
			return tailscale.Status{BackendState: "Running", Self: &tailscale.Node{ID: "mini", UserID: 1}, User: map[string]tailscale.UserProfile{"1": {ID: 1, LoginName: "owner"}}}, nil
		},
		WhoIs: func(context.Context, netip.Addr) (tailscale.WhoIs, error) {
			return tailscale.WhoIs{Node: &tailscale.WhoIsNode{StableID: "vm", Tags: []string{"tag:dev"}, User: 9}, UserProfile: &tailscale.UserProfile{ID: 9, LoginName: "tagged-devices"}}, nil
		},
	})
	run := compiledCLI(t, mac.Socket)
	target := "http://" + mac.Tailnet
	macScript(t, mac.Socket, []macCall{{method: "mac.notify", params: `{"title":"Done"}`, payload: `{"delivered":true}`}})
	notify := func(exit int) {
		t.Helper()
		out, detail, code := run(t, "--endpoint", target, "mac", "notify", "Done", "--json")
		if code != exit || exit == 0 && !strings.Contains(out, `"delivered":true`) || exit != 0 && !strings.Contains(detail, `"code":"refused"`) {
			t.Fatalf("notification: exit %d, %s %s", code, out, detail)
		}
	}
	notify(5)
	if err := os.WriteFile(grant, []byte(`{"vm_node_id":"vm","vm_tag":"tag:dev","allow_notify":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	out, detail, code := run(t, "--endpoint", target, "status")
	if code != 0 || !strings.Contains(out, "API revision  11") || !strings.Contains(out, "atelier --endpoint "+target+" api list") || strings.Contains(out, "PID") || strings.Contains(out, "Started") {
		t.Fatal(code, out, detail)
	}
	read := compiledReplies(t, run)
	for method, args := range map[string][]string{"help.all": {"api", "list"}, "server.status": {"status"}} {
		raw := peerPOST(t, target, method, "{}").Result
		got := read(target, 0, args...).Result
		if method == "server.status" {
			got = hostRow(t, string(got))["server"]
		}
		testutil.SameJSON(t, method, got, string(raw))
		if strings.Contains(string(raw), "host_id") || strings.Contains(string(raw), "job.list") || method == "help.all" && !strings.Contains(string(raw), "mac.notify") {
			t.Fatalf("unexpected notification grant: %s", raw)
		}
	}
	checkPeerError(t, read(target, 3, "whoami"), -32601, "not_found", "")
	checkPeerError(t, read(target, 4, "mac", "window", "list"), -32005, "not_supported", "")
	notify(0)
	if err := os.Remove(grant); err != nil {
		t.Fatal(err)
	}
	notify(5)
}

func TestRestrictedStatusUnsafeSelector(t *testing.T) {
	socket := filepath.Join(testutil.SocketDir(t), "restricted\x1b.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpc.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Method != "server.status" {
			t.Errorf("unexpected request %q: %v", req.Method, err)
			return
		}
		json.NewEncoder(w).Encode(rpc.Response{JSONRPC: "2.0", ID: req.ID, Result: json.RawMessage(`{"api_revision":10,"api_min_revision":10}`)})
	})}
	go srv.Serve(ln)
	defer srv.Close()
	out, detail, code := cli(t, "", "--endpoint", "unix://"+socket, "status")
	if code != 0 || strings.Contains(out, "\x1b") || strings.Contains(out, "atelier -S") || !strings.Contains(out, "api list") {
		t.Fatalf("restricted status: %d %q %q", code, out, detail)
	}
	for _, format := range [][]string{nil, {"--json"}} {
		out, detail, code := cli(t, "", append([]string{"--endpoint", "unix://" + socket, "version"}, format...)...)
		if code != 5 || !strings.Contains(out, "limited") || !strings.Contains(out, "10") || strings.Contains(out, "Atelier server") || strings.Contains(out, `"atelier_version":""`) {
			t.Errorf("limited version %d %q %q", code, out, detail)
		}
	}

}
