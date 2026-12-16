package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"

	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil"
)

type macCall struct {
	command                        []string
	method, params, payload, human string
}

// Script the provider on its private local socket. Both clients must send
// exactly the expected params in order, with no duplicate or fallback calls.
func macScript(t *testing.T, socket string, calls []macCall) {
	t.Helper()
	scriptMacReplies(t, socket, "result", calls)
}

func scriptMacReplies(t *testing.T, socket, field string, calls []macCall) {
	t.Helper()
	ctx, cancel, conn := registerMacFixture(t, socket)
	done := make(chan struct{})
	t.Cleanup(func() { cancel(); <-done })
	go func() {
		defer close(done)
		defer conn.CloseNow()
		for i, call := range calls {
			var req struct {
				Method     string
				Params, ID json.RawMessage
			}
			if err := wsjson.Read(ctx, conn, &req); err != nil {
				t.Errorf("call %d %s: %v", i, call.method, err)
				return
			}
			if req.Method != call.method {
				t.Errorf("call %d: got %s, want %s", i, req.Method, call.method)
				return
			}
			var got, want map[string]any
			if json.Unmarshal(req.Params, &got) != nil || json.Unmarshal([]byte(call.params), &want) != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("call %s: got %s want %s", req.Method, req.Params, call.params)
				return
			}
			if call.payload == "" {
				return
			}
			reply := map[string]any{"jsonrpc": "2.0", "id": req.ID, field: json.RawMessage(call.payload)}
			if err := wsjson.Write(ctx, conn, reply); err != nil {
				t.Error(err)
				return
			}
		}
	}()
}

func TestMacCommands(t *testing.T) {
	ts := tailnetServer(t, 1, "me@example.com")
	run := compiledCLI(t, ts.Socket)
	t.Setenv("HOME", t.TempDir())
	peer := "http://" + ts.Tailnet
	cases := []macCall{
		{[]string{"notify", "Build = OK"}, "mac.notify", `{"title":"Build = OK"}`, `{"delivered":true}`, "Notification"},
		{[]string{"notify", "https://example.test/?x=1"}, "mac.notify", `{"title":"https://example.test/?x=1"}`, `{"delivered":true}`, "Notification"},
		{[]string{"notify", "001", "--body=a=b c"}, "mac.notify", `{"title":"001","body":"a=b c"}`, `{"delivered":false,"reason":"notifications off"}`, "notifications off"},
		{[]string{"app", "open", "--bundle-id=com.apple.Safari"}, "mac.app.open", `{"bundle_id":"com.apple.Safari"}`, `{"opened":true,"name":"Safari"}`, "Opened Safari"},
		{[]string{"window", "list"}, "mac.window.list", "{}", `{"on_desktop":true,"windows":[{"id":42,"slot":2,"title":"Document","app":"Text","visible":true,"focused":true}]}`, "slot=2 id=42"},
		{[]string{"window", "focus", "--slot=2"}, "mac.window.focus", `{"slot":2}`, `{"focused":true,"changed":true}`, "Window focused"},
		{[]string{"space", "list"}, "mac.space.list", "{}", `{"display":"main","spaces":[{"id":17,"position":2,"name":"Desktop 1","desktop_number":1,"current":true}]}`, "position=2 id=17 desktop=1"},
		{[]string{"space", "focus", "--position=2"}, "mac.space.focus", `{"position":2}`, `{"changed":false}`, "Already on that Space"},
		{[]string{"window", "focus", "--slot=2", "--id=42"}, "mac.window.focus", `{"slot":2,"id":42}`, `{"focused":true,"changed":false}`, "already focused"},
		{[]string{"window", "cycle", "previous"}, "mac.window.cycle", `{"direction":"previous"}`, `{"changed":true}`, "Window focused"},
		{[]string{"window", "move", "--offset=-1"}, "mac.window.move", `{"offset":-1}`, `{"changed":false}`, "order unchanged"},
		{[]string{"window", "arrange", "top-left"}, "mac.window.arrange", `{"arrangement":"top-left"}`, `{"changed":true}`, "Applied window arrangement"},
		{[]string{"space", "next"}, "mac.space.next", "{}", `{"changed":true}`, "Switched Space"},
		{[]string{"space", "previous"}, "mac.space.previous", "{}", `{"changed":false}`, "Already on"},
		{[]string{"space", "move", "--from=3", "--to=1"}, "mac.space.move", `{"from":3,"to":1}`, `{"changed":true}`, "Space order changed"},
		{[]string{"space", "shift", "--offset=-1"}, "mac.space.shift", `{"offset":-1}`, `{"changed":false}`, "Space order unchanged"},
		{[]string{"desktop", "create"}, "mac.desktop.create", "{}", `{"id":7,"switched":true}`, "Created Desktop id=7"},
		{[]string{"desktop", "delete", "7"}, "mac.desktop.delete", `{"id":7}`, `{"id":7,"destination_id":2}`, "Windows moved to Desktop id=2"},
		{[]string{"quick-app", "list"}, "mac.quick_app.list", "{}", `{"apps":[{"app":"Notes","shown":true}]}`, "Notes  shown=true"},
		{[]string{"quick-app", "toggle", "/Applications/Test App.app"}, "mac.quick_app.toggle", `{"app":"/Applications/Test App.app"}`, `{"app":"Test App","shown":false}`, "Hid Test App"},
		{[]string{"config", "show"}, "mac.config.show", "{}", `{"report":"Theme: light","theme":"light","problems":[]}`, "Theme: light"},
		{[]string{"config", "check"}, "mac.config.check", "{}", `{"valid":true,"problems":[]}`, "Configuration valid"},
		{[]string{"config", "path"}, "mac.config.path", "{}", `{"path":"/tmp/My App/test.toml"}`, "/tmp/My App/test.toml\n"},
	}
	local := []macCall{
		{[]string{"config", "init"}, "mac.config.init", "{}", `{"changed":false}`, "Existing configuration preserved"},
		{[]string{"config", "reload"}, "mac.config.reload", "{}", `{"changed":true,"problems":[]}`, "Reloaded configuration"},
	}
	for _, target := range []string{"local", peer} {
		selected := cases
		rpcTarget := target
		if target == "local" {
			selected = append(selected, local...)
			rpcTarget = "unix://" + ts.Socket
		}
		var calls []macCall
		for _, c := range selected {
			calls = append(calls, c, c, c)
		}
		macScript(t, ts.Socket, calls)
		if target == peer {
			for _, c := range local {
				reply := peerPOST(t, peer, c.method, "{}")
				if reply.Error == nil || reply.Error.Data.Code != "refused" {
					t.Fatalf("peer write allowed: %+v", reply)
				}
				out, stderr, exit := run(t, append([]string{"--endpoint", peer, "mac"}, c.command...)...)
				if exit != 5 || out != "" || !strings.Contains(stderr, "--host @self") {
					t.Fatalf("denied %s: %d %q %q", c.method, exit, out, stderr)
				}
			}
		}
		for _, c := range selected {
			reply := peerPOST(t, rpcTarget, c.method, c.params)
			if !reply.valid() || reply.Error != nil {
				t.Fatalf("%s: %v", c.method, reply.Error)
			}
			args := append([]string{"--endpoint", rpcTarget, "mac"}, c.command...)
			out, stderr, exit := run(t, append(args, "--json")...)
			if exit != 0 || stderr != "" {
				t.Fatalf("%v: %d %q %q", args, exit, out, stderr)
			}
			testutil.SameJSON(t, c.method, []byte(out), string(reply.Result))
			out, stderr, exit = run(t, args...)
			if exit != 0 || stderr != "" || !strings.Contains(out, c.human) {
				t.Fatalf("%v: %d %q %q", args, exit, out, stderr)
			}
		}
		testutil.WaitFor(t, 5*time.Second, func() bool { return peerPOST(t, peer, "help.method", `{"method":"mac.notify"}`).Error != nil })
	}
	// On a lost mutation reply the connection ends without an answer.
	macScript(t, ts.Socket, []macCall{{method: "mac.window.focus", params: `{"slot":2}`}})
	out, stderr, exit := run(t, "--endpoint", peer, "mac", "window", "focus", "--slot=2", "--json")
	if exit != 7 || out != "" || !strings.Contains(stderr, "may have taken effect") {
		t.Fatalf("disconnect: %d %q %q", exit, out, stderr)
	}
}

// The provider uses a generic JSON-RPC number. The server translates its
// data.code, which must survive both the direct POST and the compiled CLI.
func TestMacNativeFailures(t *testing.T) {
	ts := tailnetServer(t, 1, "me@example.com")
	run := compiledCLI(t, ts.Socket)
	t.Setenv("HOME", t.TempDir())
	peer, local := "http://"+ts.Tailnet, "unix://"+ts.Socket
	cases := []struct {
		target, command, method, params, code, message string
		number, exit                                   int
	}{
		{peer, "window focus --slot 2 --id 42", "mac.window.focus", `{"slot":2,"id":42}`, "refused", "The slot changed.", -32001, 5},
		{peer, "desktop delete 17", "mac.desktop.delete", `{"id":17}`, "refused", "The Desktop changed.", -32001, 5},
		{local, "config reload", "mac.config.reload", "{}", "refused", "The previous configuration stays active.", -32001, 5},
		{peer, "window focus --slot 2 --id 42", "mac.window.focus", `{"slot":2,"id":42}`, "unavailable", "Atelier is busy.", -32003, 7},
		{peer, "desktop delete 17", "mac.desktop.delete", `{"id":17}`, "internal", "Completion uncertain. Check Mission Control.", -32603, 1},
	}
	var calls []macCall
	for _, tc := range cases {
		payload := fmt.Sprintf(`{"code":-32000,"message":%q,"data":{"code":%q}}`, tc.message, tc.code)
		c := macCall{method: tc.method, params: tc.params, payload: payload}
		calls = append(calls, c, c, c)
	}
	scriptMacReplies(t, ts.Socket, "error", calls)
	for _, tc := range cases {
		raw := peerPOST(t, tc.target, tc.method, tc.params)
		if !raw.valid() || raw.Error == nil || raw.Error.Data.Code != tc.code || raw.Error.Code != tc.number || raw.Error.Message != tc.message {
			t.Fatalf("%s: RPC error %+v", tc.method, raw.Error)
		}
		args := append([]string{"--endpoint", tc.target, "mac"}, strings.Fields(tc.command)...)
		out, stderr, exit := run(t, append(args, "--json")...)
		var result peerReply
		oneLine(t, stderr, &result)
		if exit != tc.exit || out != "" || !reflect.DeepEqual(result.Error, raw.Error) {
			t.Fatalf("%s: exit %d stdout %q stderr %q", tc.command, exit, out, stderr)
		}
		out, stderr, exit = run(t, args...)
		if exit != tc.exit || out != "" || !strings.Contains(stderr, tc.message) {
			t.Fatalf("%s: exit %d stdout %q stderr %q", tc.command, exit, out, stderr)
		}
	}
}

func TestNullableWindowFocus(t *testing.T) {
	run := compiledCLI(t, filepath.Join(testutil.SocketDir(t), "unused.sock"))
	data, err := json.Marshal(macMethods()["mac.window.focus"])
	if err != nil {
		t.Fatal(err)
	}
	var doc rpc.MethodDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	doc.Available = true
	doc.Result.Properties["changed"].Nullable = true
	var actions atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string
			ID     json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		var result any
		switch req.Method {
		case "server.status":
			result = map[string]int{"api_revision": 10, "api_min_revision": 10}
		case "help.method":
			result = doc
		default:
			actions.Add(1)
			result = map[string]any{"focused": true, "changed": nil}
		}
		json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer ts.Close()
	out, stderr, exit := run(t, "--endpoint", ts.URL, "mac", "window", "focus", "--slot=2")
	if exit != 4 || out != "" || !strings.Contains(stderr, "changed result") || actions.Load() != 0 {
		t.Fatalf("nullable focus: %d %q %q, %d calls", exit, out, stderr, actions.Load())
	}
}

func TestMissingMac(t *testing.T) {
	run := compiledCLI(t, filepath.Join(testutil.SocketDir(t), "unused.sock"))
	for _, tc := range []struct {
		role string
		rev  int
		hint string
	}{{"mac", 10, "Open the app"}, {"workstation", 10, "requires a Mac"}, {"mac", 6, "revision"}, {"restricted", 10, "mac.window.focus is unavailable to this caller"}} {
		var actions atomic.Int32
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Method string
				ID     json.RawMessage
			}
			if json.NewDecoder(r.Body).Decode(&req) != nil {
				t.Error("bad request")
				return
			}
			var response string
			switch req.Method {
			case "server.status":
				response = fmt.Sprintf(`"result":{"api_revision":%d,"api_min_revision":%d}`, tc.rev, tc.rev)
			case "server.whoami":
				if tc.role == "restricted" {
					response = `"error":{"code":-32601,"message":"unknown method server.whoami","data":{"code":"not_found"}}`
					break
				}
				response = fmt.Sprintf(`"result":{"host":"mini","role":%q}`, tc.role)
			case "help.method":
				response = `"error":{"code":-32601,"message":"missing","data":{"code":"not_found"}}`
			default:
				actions.Add(1)
			}
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,%s}`, req.ID, response)
		}))
		out, stderr, exit := run(t, "mac", "window", "focus", "--slot=2", "--endpoint", ts.URL, "--json")
		ts.Close()
		if exit != 4 || out != "" || !strings.Contains(stderr, tc.hint) || actions.Load() != 0 {
			t.Errorf("%+v: %d %q %q", tc, exit, out, stderr)
		}
	}
	out, stderr, exit := run(t, "mac", "window", "list", "--json")
	if exit != 7 || out != "" || !strings.Contains(stderr, "unavailable") {
		t.Errorf("offline: %d %q %q", exit, out, stderr)
	}
	for _, tc := range []struct{ group, command, want string }{
		{"window", "arrange", "bottom-quarters"}, {"window", "move", "--offset -1"},
		{"desktop", "delete", "Windows move"}, {"config", "init", "Local only"},
	} {
		out, stderr, exit := run(t, "mac", tc.group, tc.command, "--help")
		if exit != 0 || stderr != "" || !strings.Contains(out, tc.want) {
			t.Errorf("help %s %s: %d %q %q", tc.group, tc.command, exit, out, stderr)
		}
	}
	out, stderr, exit = run(t, "mac", "space", "focus", "--help")
	if exit != 0 || stderr != "" || !strings.Contains(out, "exactly one") || !strings.Contains(out, "--desktop 2") {
		t.Errorf("help: %d %q %q", exit, out, stderr)
	}
}

func TestMacReportsAndGuards(t *testing.T) {
	ts := tailnetServer(t, 1, "me@example.com")
	file := filepath.Join(t.TempDir(), "caller.toml")
	run := compiledCLI(t, ts.Socket, "ATELIER_CONFIG="+file)
	t.Setenv("HOME", t.TempDir())
	peer := "http://" + ts.Tailnet
	partial := macCall{[]string{"desktop", "create"}, "mac.desktop.create", "{}", `{"id":73,"switched":false,"reason":"Switch failed."}`, "Created Desktop id=73"}
	invalid := macCall{[]string{"config", "check"}, "mac.config.check", "{}", `{"valid":false,"problems":[{"location":"line 3","message":"Invalid value"}]}`, "line 3  Invalid value"}
	macScript(t, ts.Socket, []macCall{partial, partial, partial, invalid, invalid, invalid})
	for _, args := range [][]string{
		{"desktop", "delete"}, {"desktop", "delete", "0"}, {"window", "arrange", "nope"},
		{"window", "move", "--offset=-1", "--slot=2"}, {"space", "shift", "--position=1", "--offset=-2"},
		{"config", "init", "path=/tmp/other"},
	} {
		if out, _, exit := run(t, append([]string{"mac"}, args...)...); exit != 2 || out != "" {
			t.Errorf("%v: exit %d, stdout %q", args, exit, out)
		}
	}
	for _, c := range []macCall{partial, invalid} {
		reply := peerPOST(t, peer, c.method, "{}")
		args := append([]string{"--endpoint", peer, "mac"}, c.command...)
		out, stderr, exit := run(t, append(args, "--json")...)
		if exit != 1 || stderr != "" || reply.Error != nil {
			t.Fatalf("%s: %d %q %q %+v", c.method, exit, out, stderr, reply)
		}
		testutil.SameJSON(t, c.method, []byte(out), string(reply.Result))
		if out, stderr, exit := run(t, args...); exit != 1 || stderr != "" || !strings.Contains(out, c.human) {
			t.Fatalf("%s: %d %q %q", c.method, exit, out, stderr)
		}
	}
	offline := "unix://" + filepath.Join(testutil.SocketDir(t), "offline.sock")
	if _, _, exit := run(t, "--endpoint", offline, "mac", "config", "init"); exit != 7 {
		t.Errorf("offline init exit %d", exit)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("caller file after failed init: %v", err)
	}
}

func TestPrintLargeDesktopIDs(t *testing.T) {
	var out strings.Builder
	err := printMacResult(&out, "desktop.delete", json.RawMessage(`{"id":9007199254740993,"destination_id":9007199254740995}`), false)
	if err != nil || out.String() != "Deleted Desktop id=9007199254740993. Windows moved to Desktop id=9007199254740995.\n" {
		t.Fatalf("large IDs: %q, %v", out.String(), err)
	}
}

func TestLegacySubjectAssignments(t *testing.T) {
	noLocalServer(t)
	for _, args := range []string{"mac notify title=hello", "mac notify body=text", "service restart name=rex", "mac desktop delete id=1", "mac desktop delete 1=2", "job get job_id=job_123"} {
		_, detail, code := cli(t, "", strings.Fields(args)...)
		if code != 2 || !strings.Contains(detail, "positional") {
			t.Error(args, code, detail)
		}
	}
}
