package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/jeremytondo/atelier/internal/osapi"
	"github.com/jeremytondo/atelier/internal/testutil"
)

// Two saved test windows. The state outlives both the provider socket and
// server. Count requests separately from effects so even a replay that
// re-focuses the same window is visible.
type testWorkspace struct {
	focused, calls, attempts, changes atomic.Int32
	loseReply                         atomic.Bool
}

func (w *testWorkspace) connect(t *testing.T, socket string) {
	t.Helper()
	ctx, cancel, conn := registerMacFixture(t, socket)
	done := make(chan struct{})
	t.Cleanup(func() { cancel(); <-done })
	go func() {
		defer close(done)
		defer conn.CloseNow()
		for {
			var req struct {
				ID     json.RawMessage
				Method string
				Params struct{ Slot, ID int32 }
			}
			if err := wsjson.Read(ctx, conn, &req); err != nil {
				return
			}
			w.calls.Add(1)
			var reply string
			switch req.Method {
			case "mac.window.list":
				id := w.focused.Load()
				reply = fmt.Sprintf(`"result":{"on_desktop":true,"windows":[
					{"slot":1,"id":41,"app":"Test","title":"A","visible":true,"focused":%t},
					{"slot":2,"id":42,"app":"Test","title":"B","visible":true,"focused":%t}]}`, id == 41, id == 42)
			case "mac.window.focus":
				w.attempts.Add(1)
				p := req.Params
				if p.Slot < 1 || p.Slot > 2 || p.ID != p.Slot+40 {
					reply = `"error":{"code":-32001,"message":"Slot changed. List windows again.","data":{"code":"refused"}}`
					break
				}
				changed := w.focused.Swap(p.ID) != p.ID
				if changed {
					w.changes.Add(1)
				}
				if w.loseReply.Swap(false) {
					return
				}
				reply = fmt.Sprintf(`"result":{"focused":true,"changed":%t}`, changed)
			default:
				t.Errorf("unexpected forwarding to workspace: %s", req.Method)
				return
			}
			if err := conn.Write(ctx, websocket.MessageText, []byte(`{"jsonrpc":"2.0","id":`+string(req.ID)+`,`+reply+`}`)); err != nil {
				t.Error(err)
				return
			}
		}
	}()
}

func TestWorkspaceRecovery(t *testing.T) {
	// The default socket also has a working provider. No -S failure may
	// substitute that machine, even for a read.
	here := startServer(t)
	run := compiledCLI(t, here.Socket)
	t.Setenv("HOME", t.TempDir())
	var other, app testWorkspace
	other.focused.Store(41)
	other.connect(t, here.Socket)
	defer func() {
		if calls := other.calls.Load(); calls != 0 {
			t.Errorf("default workspace received %d calls", calls)
		}
	}()
	for _, start := range []struct{ args, want string }{
		{"mac window focus --help", "--slot 2"},
		{"--host @self skill show", "--slot 2 --id 42"},
	} {
		out, stderr, exit := run(t, strings.Fields(start.args)...)
		if exit != 0 || stderr != "" || !strings.Contains(out, start.want) || strings.Contains(out, "atelier-mac") {
			t.Fatalf("%s: %d %q %q", start.args, exit, out, stderr)
		}
	}

	ts := tailnetServer(t, 1, "me@example.com")
	local, peer := "unix://"+ts.Socket, "http://"+ts.Tailnet
	cli := compiledReplies(t, run)
	app.focused.Store(41)
	app.connect(t, ts.Socket)
	rpc := func(method, params string) peerReply {
		t.Helper()
		reply := peerPOST(t, peer, method, params)
		if !reply.valid() {
			t.Fatalf("%s: invalid reply %+v", method, reply)
		}
		return reply
	}
	identity := func() (string, string) {
		t.Helper()
		var status struct {
			Host     string `json:"host_id"`
			Instance string `json:"instance_id"`
		}
		raw := rpc("server.status", "{}").Result
		if json.Unmarshal(raw, &status) != nil || status.Host == "" || status.Instance == "" {
			t.Fatalf("missing identity: %s", raw)
		}
		for _, target := range []string{local, peer} {
			var who struct {
				Host string `json:"host_id"`
			}
			if json.Unmarshal(cli(target, 0, "whoami").Result, &who) != nil || who.Host != status.Host {
				t.Fatalf("%s: wrong target %+v, want %s", target, who, status.Host)
			}
		}
		return status.Host, status.Instance
	}
	check := func(id, attempts, changes int32) {
		t.Helper()
		raw := rpc("mac.window.list", "{}").Result
		var list struct {
			Windows []struct {
				ID, Slot int32
				Focused  bool
			}
		}
		if json.Unmarshal(raw, &list) != nil || len(list.Windows) != 2 {
			t.Fatalf("list: %s", raw)
		}
		for i, w := range list.Windows {
			if w.Slot != int32(i+1) || w.ID != int32(i+41) || w.Focused != (id == w.ID) {
				t.Fatalf("want focus %d, got %s", id, raw)
			}
		}
		for _, target := range []string{local, peer} {
			testutil.SameJSON(t, target, cli(target, 0, "mac", "window", "list").Result, string(raw))
		}
		if app.attempts.Load() != attempts || app.changes.Load() != changes {
			t.Fatalf("focus attempts/effects %d/%d, want %d/%d", app.attempts.Load(), app.changes.Load(), attempts, changes)
		}
	}
	const focus = "mac.window.focus"
	host, instance := identity()
	check(41, 0, 0)
	first := cli(local, 0, "mac", "window", "focus", "--slot=2", "--id=42")
	testutil.SameJSON(t, "local focus", first.Result, `{"focused":true,"changed":true}`)
	check(42, 1, 1)
	restore := rpc(focus, `{"slot":1,"id":41}`)
	testutil.SameJSON(t, "RPC restore", restore.Result, string(first.Result))
	check(41, 2, 2)
	second := cli(peer, 0, "mac", "window", "focus", "--slot=2", "--id=42")
	testutil.SameJSON(t, "peer focus", second.Result, string(first.Result))
	check(42, 3, 3)

	checkPeerError(t, rpc("mac.config.init", "{}"), -32001, "refused", "")
	checkPeerError(t, cli(peer, 5, "mac", "config", "init"), -32001, "refused", "")
	checkPeerError(t, rpc(focus, `{"slot":1,"id":42}`), -32001, "refused", "")
	checkPeerError(t, cli(peer, 5, "mac", "window", "focus", "--slot=1", "--id=42"), -32001, "refused", "")
	check(42, 5, 3)

	// The mutation succeeded. The client cannot know that from its reply.
	app.loseReply.Store(true)
	lost := cli(peer, 7, "mac", "window", "focus", "--slot=1", "--id=41")
	checkPeerError(t, lost, -32003, "unavailable", "")
	if !strings.Contains(lost.Error.Message, "may have taken effect") {
		t.Fatal(lost.Error.Message)
	}
	testutil.WaitFor(t, 5*time.Second, func() bool { return rpc("help.method", `{"method":"mac.window.focus"}`).Error != nil })
	checkPeerError(t, cli(peer, 4, "mac", "window", "focus", "--slot=2", "--id=42"), -32005, "not_supported", "")
	app.connect(t, ts.Socket)
	check(41, 6, 4)

	ts.Stop(t)
	for _, target := range []string{local, peer} {
		checkPeerError(t, cli(target, 7, "mac", "window", "focus", "--slot=2", "--id=42"), -32003, "unavailable", "")
	}
	ts = tailnetServerIn(t, ts.Dir, 1, "me@example.com")
	peer = "http://" + ts.Tailnet
	app.connect(t, ts.Socket)
	if h, i := identity(); h != host || i == instance {
		t.Fatalf("restart: host %s -> %s, instance %s -> %s", host, h, instance, i)
	}
	check(41, 6, 4)
	testutil.SameJSON(t, "recovered focus", cli(peer, 0, "mac", "window", "focus", "--slot=2", "--id=42").Result, string(first.Result))
	check(42, 7, 5)
	testutil.SameJSON(t, "restore", rpc(focus, `{"slot":1,"id":41}`).Result, string(first.Result))
	check(41, 8, 6)
}

// The successful operations, their readbacks and log streams are exercised
// in the individual suites. Here the same bad inputs go through the CLI's
// key=value decoder and an independent POST to one simulated Linux host.
func TestMachineControlBadRequests(t *testing.T) {
	ts := tailnetServer(t, 1, "me@example.com")
	peer := "http://" + ts.Tailnet
	run := compiledCLI(t, filepath.Join(testutil.SocketDir(t), "unused.sock"))
	t.Setenv("HOME", t.TempDir())
	manager, image := &fakeSystemd{}, updatableOS()
	serveServices(t, ts, manager)
	osapi.Register(ts.Server, osapi.Config{Available: func() bool { return true }, Runner: image.runner})
	home := serveTools(t, ts)
	for _, tc := range []struct{ command, method, params, field string }{
		{"service restart rex --force", "service.restart", `{"name":"rex","force":true}`, "force"},
		{"os switch stabel --reboot=false", "os.switch", `{"channel":"stabel","reboot":false}`, "channel"},
		{"tools update node -- --bump", "tools.update", `{"tools":["node","--bump"]}`, "tools"},
	} {
		t.Run(tc.method, func(t *testing.T) {
			cli := compiledReplies(t, run)
			raw := peerPOST(t, peer, tc.method, tc.params)
			if !raw.valid() {
				t.Fatalf("invalid response: %+v", raw)
			}
			checkPeerError(t, raw, -32602, "bad_request", tc.field)
			checkPeerError(t, cli(peer, 2, strings.Fields(tc.command)...), -32602, "bad_request", tc.field)
		})
	}
	if _, err := os.Stat(filepath.Join(home, "calls")); !os.IsNotExist(err) {
		t.Errorf("mise call log: %v", err)
	}
	if calls := image.Calls(); len(calls) != 0 {
		t.Errorf("OS ran %q", calls)
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	// Capability discovery probes the manager with a read-only show.
	for _, call := range manager.calls {
		if !strings.HasPrefix(call, "systemctl --user show ") {
			t.Errorf("service manager ran %q", call)
		}
	}
}
