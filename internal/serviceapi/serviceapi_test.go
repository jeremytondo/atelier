package serviceapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/op"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/service"
	"github.com/jeremytondo/atelier/internal/serviceapi"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
)

const uid = 501

// The commands that read each service's state.
func showCall(unit string) string {
	return "systemctl --user show --timestamp=utc " + unit + " --property=LoadState,ActiveState,SubState,UnitFileState,MainPID,ActiveEnterTimestamp"
}

func printCall(label string) string {
	return fmt.Sprintf("launchctl print gui/%d/%s", uid, label)
}

// probeCall is what checks the service manager on platform.
func probeCall(platform service.Platform) string {
	if platform == service.MacOS {
		return printCall("dev.atelier.server")
	}
	return showCall("atelier.service")
}

// fakeRunner stands in for systemctl, journalctl, launchctl and tail. It
// never runs a program.
type fakeRunner struct {
	mu      sync.Mutex
	replies map[string]reply
	calls   []string
	// logLines is what journalctl and tail write; following, they then
	// write follow, and block until ctx is done.
	logLines []string
	follow   []string
}

type reply struct {
	out string
	err error
}

func (f *fakeRunner) reply(call, out string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.replies == nil {
		f.replies = map[string]reply{}
	}
	f.replies[call] = reply{out, err}
}

func (f *fakeRunner) record(name string, args []string) string {
	call := strings.Join(append([]string{name}, args...), " ")
	f.mu.Lock()
	f.calls = append(f.calls, call)
	f.mu.Unlock()
	return call
}

func (f *fakeRunner) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *fakeRunner) Output(_ context.Context, name string, args ...string) (string, error) {
	call := f.record(name, args)
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.replies[call]
	if !ok {
		return "", fmt.Errorf("%s: the fake has no answer", call)
	}
	return r.out, r.err
}

func (f *fakeRunner) Run(ctx context.Context, stdout, _ io.Writer, name string, args ...string) error {
	f.record(name, args)
	if name != "journalctl" && name != "tail" {
		return fmt.Errorf("%s ran", name)
	}
	for _, l := range f.logLines {
		fmt.Fprintln(stdout, l)
	}
	if !slices.Contains(args, "--follow") && !slices.Contains(args, "-F") {
		return nil
	}
	for _, l := range f.follow {
		fmt.Fprintln(stdout, l)
	}
	<-ctx.Done()
	return ctx.Err()
}

// machine is a fake machine's services, all installed and running.
func machine(platform service.Platform) *fakeRunner {
	f := &fakeRunner{}
	if platform == service.MacOS {
		for label, pid := range map[string]int{"dev.atelier.server": 2210, "com.t3tools.t3code.service": 2300} {
			f.reply(printCall(label), fmt.Sprintf("gui/%d/%s = {\n\tstate = running\n\tpid = %d\n}", uid, label, pid), nil)
		}
		return f
	}
	for unit, pid := range map[string]int{"atelier.service": 2210, "rex.service": 13257, "t3code.service": 2300} {
		f.reply(showCall(unit), fmt.Sprintf("LoadState=loaded\nActiveState=active\nSubState=running\nUnitFileState=enabled\nMainPID=%d\nActiveEnterTimestamp=Sun 2026-11-29 06:55:24 UTC", pid), nil)
	}
	return f
}

type env struct {
	ts     *testserver.Server
	c      *client.Client
	runner *fakeRunner
	home   string
}

// start serves service.* for platform on a fake machine.
func start(t *testing.T, platform service.Platform, runner *fakeRunner, delay time.Duration) env {
	t.Helper()
	return startWith(t, runner, serviceapi.Config{Platform: platform, SelfRestartDelay: delay})
}

// startWith serves service.* configured by cfg, in a new home, on a fake
// machine.
func startWith(t *testing.T, runner *fakeRunner, cfg serviceapi.Config) env {
	t.Helper()
	home := t.TempDir()
	e := env{runner: runner, home: home}
	e.ts = testserver.Start(t)
	cfg.Home, cfg.UID, cfg.Runner = home, new(uid), runner
	if cfg.T3Home == "" {
		cfg.T3Home = filepath.Join(home, ".t3")
	}
	serviceapi.Register(e.ts.Server, cfg)
	target, err := client.Resolve(context.Background(), "unix://"+e.ts.Socket)
	if err != nil {
		t.Fatal(err)
	}
	e.c = client.New(target)
	t.Cleanup(e.c.Close)
	return e
}

func call(t *testing.T, c *client.Client, method, params string) (json.RawMessage, *rpc.Error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := c.Call(ctx, method, json.RawMessage(params))
	if err != nil {
		var e *rpc.Error
		if !errors.As(err, &e) {
			t.Fatalf("%s: %v", method, err)
		}
		return nil, e
	}
	return res, nil
}

func mustCall[T any](t *testing.T, c *client.Client, method, params string) T {
	t.Helper()
	res, e := call(t, c, method, params)
	if e != nil {
		t.Fatalf("%s %s = %v", method, params, e)
	}
	var v T
	if err := json.Unmarshal(res, &v); err != nil {
		t.Fatalf("%s returned %s: %v", method, res, err)
	}
	return v
}

func startOp(t *testing.T, c *client.Client, method, params string) string {
	t.Helper()
	snap := mustCall[op.Snapshot](t, c, method, params)
	if snap.OpID == "" || snap.State != op.Running || snap.Kind != method {
		t.Fatalf("%s returned %+v, want a running op", method, snap)
	}
	return snap.OpID
}

func wait(t *testing.T, c *client.Client, id string) op.Snapshot {
	t.Helper()
	w := mustCall[op.Waited](t, c, "op.wait", `{"op_id":"`+id+`","timeout":"5s"}`)
	if !w.Done {
		t.Fatalf("op %s still running", id)
	}
	return w.Snapshot
}

func getLogs(t *testing.T, c *client.Client, id string) []string {
	t.Helper()
	snap := mustCall[op.Snapshot](t, c, "op.get", `{"op_id":"`+id+`","include_logs":true}`)
	var lines []string
	for _, l := range snap.Logs {
		lines = append(lines, l.Line)
	}
	return lines
}

func wantCode(t *testing.T, e *rpc.Error, code rpc.ErrorCode) {
	t.Helper()
	if e == nil || e.Data.Code != code {
		t.Fatalf("error = %v, want %s", e, code)
	}
}

var platforms = []service.Platform{service.Linux, service.MacOS}

func TestList(t *testing.T) {
	since := time.Date(2026, 11, 29, 6, 55, 24, 0, time.UTC)
	want := map[service.Platform][]serviceapi.Service{
		service.Linux: {
			{Name: "atelier", Manager: "systemd", Unit: "atelier.service", State: "active", Active: true, Detail: "running, enabled", PID: 2210, Since: &since},
			{Name: "rex", Manager: "systemd", Unit: "rex.service", State: "failed", Detail: "enabled"},
			{Name: "t3", Manager: "systemd", Unit: "t3code.service", State: "not-found", Detail: "dead"},
		},
		service.MacOS: {
			{Name: "atelier", Manager: "launchd", Unit: "dev.atelier.server", State: "running", Active: true, Detail: "pid 2210", PID: 2210},
			{Name: "rex", Manager: "launchd", State: "unsupported", Error: "rex installs no launchd service on macOS: `rex server install` sets one up on Linux and Windows only"},
			{Name: "t3", Manager: "launchd", Unit: "com.t3tools.t3code.service", State: "unknown", Error: "launchctl print: Bad request"},
		},
	}
	for _, platform := range platforms {
		t.Run(string(platform), func(t *testing.T) {
			runner := machine(platform)
			if platform == service.Linux {
				runner.reply(showCall("rex.service"), "LoadState=loaded\nActiveState=failed\nSubState=failed\nUnitFileState=enabled\nMainPID=0\nActiveEnterTimestamp=", nil)
				runner.reply(showCall("t3code.service"), "LoadState=not-found\nActiveState=inactive\nSubState=dead\nUnitFileState=\nMainPID=0\nActiveEnterTimestamp=", nil)
			} else {
				runner.reply(printCall("com.t3tools.t3code.service"), "", errors.New("launchctl print: Bad request"))
			}
			e := start(t, platform, runner, 0)
			got := mustCall[serviceapi.List](t, e.c, "service.list", `{}`)
			if len(got.Services) != len(want[platform]) {
				t.Fatalf("service.list = %+v", got)
			}
			for i, w := range want[platform] {
				g := got.Services[i]
				sameSince := (g.Since == nil) == (w.Since == nil) && (g.Since == nil || g.Since.Equal(*w.Since))
				g.Since, w.Since = nil, nil
				if g != w || !sameSince {
					t.Errorf("service %d = %+v (since %v), want %+v", i, got.Services[i], got.Services[i].Since, want[platform][i])
				}
			}
		})
	}
}

// TestRestartSafety refuses any name outside the table, and rex on macOS,
// without running anything for them.
func TestRestartSafety(t *testing.T) {
	for _, platform := range platforms {
		t.Run(string(platform), func(t *testing.T) {
			e := start(t, platform, machine(platform), 0)
			for _, name := range []string{"nginx", "rex.service", "t3code", "dev.atelier.server", "ATELIER", "", "../rex", "rex --now", "atelier.service"} {
				params, _ := json.Marshal(map[string]string{"name": name})
				for _, method := range []string{"service.restart", "service.logs"} {
					_, err := call(t, e.c, method, string(params))
					wantCode(t, err, rpc.CodeNotFound)
					if err.Data.Field != "name" {
						t.Errorf("%s %s: field %q, want name", method, params, err.Data.Field)
					}
				}
			}
			_, err := call(t, e.c, "service.restart", `{"name":"rex","now":true}`)
			wantCode(t, err, rpc.CodeBadRequest)
			if platform == service.MacOS {
				_, err := call(t, e.c, "service.restart", `{"name":"rex"}`)
				wantCode(t, err, rpc.CodeNotSupported)
				_, err = call(t, e.c, "service.logs", `{"name":"rex"}`)
				wantCode(t, err, rpc.CodeNotSupported)
			}
			// Nothing ran but the capability check.
			for _, c := range e.runner.Calls() {
				if c != probeCall(platform) {
					t.Errorf("ran %q", c)
				}
			}
		})
	}
}

func TestRestart(t *testing.T) {
	restart := map[service.Platform]string{
		service.Linux: "systemctl --user restart rex.service",
		service.MacOS: fmt.Sprintf("launchctl kickstart -k gui/%d/com.t3tools.t3code.service", uid),
	}
	name := map[service.Platform]string{service.Linux: "rex", service.MacOS: "t3"}
	for _, platform := range platforms {
		t.Run(string(platform), func(t *testing.T) {
			runner := machine(platform)
			runner.reply(restart[platform], "", nil)
			e := start(t, platform, runner, 0)
			id := startOp(t, e.c, "service.restart", `{"name":"`+name[platform]+`"}`)
			snap := wait(t, e.c, id)
			if snap.State != op.Succeeded {
				t.Fatalf("op = %+v", snap)
			}
			var res serviceapi.Service
			if err := json.Unmarshal(snap.Result, &res); err != nil || string(res.Name) != name[platform] || !res.Active {
				t.Errorf("result = %s, want %s active", snap.Result, name[platform])
			}
			if n := countCalls(runner, restart[platform]); n != 1 {
				t.Errorf("restarted %d times, want once; calls %q", n, runner.Calls())
			}
			// Only the service named was restarted.
			for _, c := range runner.Calls() {
				if strings.Contains(c, "restart") || strings.Contains(c, "kickstart") || strings.Contains(c, "bootstrap") {
					if c != restart[platform] {
						t.Errorf("ran %q", c)
					}
				}
			}
		})
	}
}

func countCalls(f *fakeRunner, call string) int {
	n := 0
	for _, c := range f.Calls() {
		if c == call {
			n++
		}
	}
	return n
}

// TestRestartNotInstalled never starts a service that isn't installed.
func TestRestartNotInstalled(t *testing.T) {
	for _, platform := range platforms {
		t.Run(string(platform), func(t *testing.T) {
			runner := machine(platform)
			if platform == service.MacOS {
				runner.reply(printCall("com.t3tools.t3code.service"), "", errors.New(`Could not find service "com.t3tools.t3code.service" in domain for user gui: 501`))
			} else {
				runner.reply(showCall("t3code.service"), "LoadState=not-found\nActiveState=inactive\nSubState=dead", nil)
			}
			e := start(t, platform, runner, 0)
			_, err := call(t, e.c, "service.restart", `{"name":"t3"}`)
			wantCode(t, err, rpc.CodeNotFound)
			for _, c := range runner.Calls() {
				if !strings.Contains(c, " show ") && !strings.Contains(c, " print ") {
					t.Errorf("ran %q", c)
				}
			}
		})
	}
}

// selfRestart is the command that restarts atelier on platform.
var selfRestart = map[service.Platform]string{
	service.Linux: "systemctl --user --no-block restart atelier.service",
	service.MacOS: fmt.Sprintf("launchctl kickstart -k gui/%d/dev.atelier.server", uid),
}

// TestRestartSelfIsDeferred answers before restarting atelier, and can be
// canceled until it does.
func TestRestartSelfIsDeferred(t *testing.T) {
	for _, platform := range platforms {
		t.Run(string(platform), func(t *testing.T) {
			runner := machine(platform)
			runner.reply(selfRestart[platform], "", nil)
			e := start(t, platform, runner, time.Hour)
			id := startOp(t, e.c, "service.restart", `{"name":"atelier"}`)
			if n := countCalls(runner, selfRestart[platform]); n != 0 {
				t.Fatalf("restarted before answering")
			}
			// One restart at a time.
			_, err := call(t, e.c, "service.restart", `{"name":"atelier"}`)
			wantCode(t, err, rpc.CodeUnavailable)
			if !strings.Contains(err.Message, id) {
				t.Errorf("overlapping restart = %v, want it to name %s", err, id)
			}
			snap := mustCall[op.Snapshot](t, e.c, "op.cancel", `{"op_id":"`+id+`"}`)
			if snap.State != op.Canceled {
				t.Fatalf("op.cancel = %+v, want canceled", snap)
			}
			if n := countCalls(runner, selfRestart[platform]); n != 0 {
				t.Errorf("restarted %d times after cancel", n)
			}
			// Once it has ended, another may start.
			id = startOp(t, e.c, "service.restart", `{"name":"atelier"}`)
			mustCall[op.Snapshot](t, e.c, "op.cancel", `{"op_id":"`+id+`"}`)
		})
	}
}

// TestRestartSelf ends as succeeded once the service manager stops the
// server, even if that kills the command that asked it to, and fails if the
// server outlives the restart.
func TestRestartSelf(t *testing.T) {
	for _, platform := range platforms {
		for _, tc := range []struct {
			name string
			err  error
		}{
			{"asked", nil},
			{"killed", errors.New("launchctl kickstart: signal: terminated")},
		} {
			t.Run(string(platform)+"/"+tc.name, func(t *testing.T) {
				runner := machine(platform)
				runner.reply(selfRestart[platform], "", tc.err)
				e := startWith(t, runner, serviceapi.Config{Platform: platform, SelfRestartDelay: time.Millisecond, SelfRestartWait: time.Hour})
				id := startOp(t, e.c, "service.restart", `{"name":"atelier"}`)
				testutil.WaitFor(t, 5*time.Second, func() bool { return countCalls(runner, selfRestart[platform]) == 1 })
				if logs := getLogs(t, e.c, id); len(logs) == 0 || !strings.Contains(logs[0], "instance_id") {
					t.Errorf("logs = %q, want the reconnect note", logs)
				}
				// The service manager stops this server.
				e.ts.Stop(t)
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				snap, err := e.ts.Ops().Await(ctx, id, 5*time.Second)
				if err != nil || snap.State != op.Succeeded {
					t.Errorf("op = %+v, %v; want succeeded", snap, err)
				}
			})
		}
		t.Run(string(platform)+"/outlived", func(t *testing.T) {
			runner := machine(platform)
			runner.reply(selfRestart[platform], "", nil)
			e := startWith(t, runner, serviceapi.Config{Platform: platform, SelfRestartDelay: time.Millisecond, SelfRestartWait: time.Millisecond})
			snap := wait(t, e.c, startOp(t, e.c, "service.restart", `{"name":"atelier"}`))
			if snap.State != op.Failed || snap.Error == nil || !strings.Contains(snap.Error.Message, "still running") {
				t.Errorf("op = %+v, want failed as still running", snap)
			}
		})
	}
}

// TestRestartUnloadedLaunchAgent bootstraps a LaunchAgent launchd hasn't
// loaded, when its plist is there.
func TestRestartUnloadedLaunchAgent(t *testing.T) {
	runner := machine(service.MacOS)
	label := "com.t3tools.t3code.service"
	runner.reply(printCall(label), "", errors.New(`Could not find service "com.t3tools.t3code.service" in domain for user gui: 501`))
	e := start(t, service.MacOS, runner, 0)
	plist := filepath.Join(e.home, "Library/LaunchAgents", label+".plist")
	if err := os.MkdirAll(filepath.Dir(plist), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plist, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	bootstrap := fmt.Sprintf("launchctl bootstrap gui/%d %s", uid, plist)
	runner.reply(bootstrap, "", nil)
	snap := wait(t, e.c, startOp(t, e.c, "service.restart", `{"name":"t3"}`))
	if snap.State != op.Succeeded || countCalls(runner, bootstrap) != 1 {
		t.Errorf("op = %+v, calls %q; want %q once", snap, runner.Calls(), bootstrap)
	}
}

func TestLogs(t *testing.T) {
	type tc struct {
		name, params string
		// file is the log file under home, if the service has one.
		file string
		want string
	}
	cases := map[service.Platform][]tc{
		service.Linux: {
			{name: "rex default", params: `{"name":"rex"}`, want: "journalctl --user --unit rex.service --no-pager --lines 200"},
			{name: "atelier lines", params: `{"name":"atelier","lines":50}`, want: "journalctl --user --unit atelier.service --no-pager --lines 50"},
			{name: "t3 file", params: `{"name":"t3","lines":0}`, file: ".t3/userdata/logs/boot-service.log", want: "tail -n 0 -- {file}"},
			{name: "t3 no file", params: `{"name":"t3","lines":7}`, want: "journalctl --user --unit t3code.service --no-pager --lines 7"},
		},
		service.MacOS: {
			{name: "atelier", params: `{"name":"atelier","lines":2000}`, file: "Library/Logs/Atelier/server.log", want: "tail -n 2000 -- {file}"},
			{name: "t3", params: `{"name":"t3"}`, file: ".t3/userdata/logs/boot-service.log", want: "tail -n 200 -- {file}"},
		},
	}
	for _, platform := range platforms {
		for _, c := range cases[platform] {
			t.Run(string(platform)+"/"+c.name, func(t *testing.T) {
				runner := machine(platform)
				runner.logLines = []string{"first line", "second line"}
				e := start(t, platform, runner, 0)
				want := c.want
				source := "journal"
				if c.file != "" {
					path := filepath.Join(e.home, c.file)
					if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, nil, 0o644); err != nil {
						t.Fatal(err)
					}
					want = strings.ReplaceAll(want, "{file}", path)
					source = path
				}
				id := startOp(t, e.c, "service.logs", c.params)
				snap := wait(t, e.c, id)
				if snap.State != op.Succeeded {
					t.Fatalf("op = %+v", snap)
				}
				var res serviceapi.LogsResult
				if err := json.Unmarshal(snap.Result, &res); err != nil || res.Source != source {
					t.Errorf("result = %s, want source %s", snap.Result, source)
				}
				if logs := getLogs(t, e.c, id); !slices.Equal(logs, runner.logLines) {
					t.Errorf("logs = %q, want %q", logs, runner.logLines)
				}
				if n := countCalls(runner, want); n != 1 {
					t.Errorf("calls %q, want %q once", runner.Calls(), want)
				}
			})
		}
	}
}

func TestLogsErrors(t *testing.T) {
	e := start(t, service.MacOS, machine(service.MacOS), 0)
	for _, params := range []string{`{"name":"rex","lines":-1}`, `{"name":"t3","lines":2001}`, `{"name":"t3","lines":"10"}`, `{"name":"t3","follow":"yes"}`} {
		_, err := call(t, e.c, "service.logs", params)
		if params == `{"name":"rex","lines":-1}` {
			// rex isn't managed on macOS, whatever else is asked.
			wantCode(t, err, rpc.CodeNotSupported)
			continue
		}
		wantCode(t, err, rpc.CodeBadRequest)
	}
	// On macOS, there's no journal to fall back on.
	snap := wait(t, e.c, startOp(t, e.c, "service.logs", `{"name":"atelier"}`))
	if snap.State != op.Failed || snap.Error == nil || snap.Error.Code != rpc.CodeNotFound {
		t.Errorf("logs without a log file = %+v, want not_found", snap)
	}
}

// TestRelativeT3Home ignores a $T3CODE_HOME that isn't an absolute path.
func TestRelativeT3Home(t *testing.T) {
	e := startWith(t, machine(service.Linux), serviceapi.Config{Platform: service.Linux, T3Home: "relative/t3"})
	path := filepath.Join(e.home, ".t3/userdata/logs/boot-service.log")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	snap := wait(t, e.c, startOp(t, e.c, "service.logs", `{"name":"t3"}`))
	var res serviceapi.LogsResult
	if err := json.Unmarshal(snap.Result, &res); err != nil || res.Source != path {
		t.Errorf("logs = %+v, want source %s", snap, path)
	}
}

// TestLogsFollow streams lines until op.cancel, on both platforms.
func TestLogsFollow(t *testing.T) {
	want := map[service.Platform]string{
		service.Linux: "journalctl --user --unit rex.service --no-pager --lines 1 --follow",
		service.MacOS: "tail -n 1 -F -- {file}",
	}
	name := map[service.Platform]string{service.Linux: "rex", service.MacOS: "atelier"}
	for _, platform := range platforms {
		t.Run(string(platform), func(t *testing.T) {
			runner := machine(platform)
			runner.logLines = []string{"old"}
			runner.follow = []string{"new 1", "new 2"}
			e := start(t, platform, runner, 0)
			call := want[platform]
			if platform == service.MacOS {
				path := filepath.Join(e.home, "Library/Logs/Atelier/server.log")
				os.MkdirAll(filepath.Dir(path), 0o755)
				if err := os.WriteFile(path, nil, 0o644); err != nil {
					t.Fatal(err)
				}
				call = strings.ReplaceAll(call, "{file}", path)
			}
			id := startOp(t, e.c, "service.logs", `{"name":"`+name[platform]+`","lines":1,"follow":true}`)
			testutil.WaitFor(t, 5*time.Second, func() bool { return len(getLogs(t, e.c, id)) == 3 })
			if logs := getLogs(t, e.c, id); !slices.Equal(logs, []string{"old", "new 1", "new 2"}) {
				t.Errorf("logs = %q", logs)
			}
			if snap := mustCall[op.Snapshot](t, e.c, "op.get", `{"op_id":"`+id+`"}`); snap.State != op.Running {
				t.Fatalf("following op = %+v, want running", snap)
			}
			snap := mustCall[op.Snapshot](t, e.c, "op.cancel", `{"op_id":"`+id+`"}`)
			if snap.State != op.Canceled {
				t.Errorf("op.cancel = %+v, want canceled", snap)
			}
			if n := countCalls(runner, call); n != 1 {
				t.Errorf("calls %q, want %q once", runner.Calls(), call)
			}
		})
	}
}

func TestCapabilityGating(t *testing.T) {
	type tc struct {
		platform service.Platform
		probeErr error
		capName  string
		live     bool
	}
	for _, c := range []tc{
		{service.Linux, nil, "systemd", true},
		{service.Linux, errors.New("Failed to connect to bus: No medium found"), "systemd", false},
		{service.MacOS, nil, "launchd", true},
		{service.MacOS, errors.New("launchctl print: Bad request"), "launchd", false},
		{"windows", nil, "systemd", false},
	} {
		t.Run(fmt.Sprintf("%s/%v", c.platform, c.live), func(t *testing.T) {
			runner := &fakeRunner{}
			if c.platform != "windows" {
				runner = machine(c.platform)
			}
			if c.probeErr != nil {
				runner.reply(probeCall(c.platform), "", c.probeErr)
			}
			e := start(t, c.platform, runner, 0)
			status := mustCall[struct {
				Capabilities []string `json:"capabilities"`
			}](t, e.c, "server.status", `{}`)
			other := map[string]string{"systemd": "launchd", "launchd": "systemd"}[c.capName]
			if slices.Contains(status.Capabilities, c.capName) != c.live || slices.Contains(status.Capabilities, other) {
				t.Errorf("capabilities = %q, want %s live = %v and no %s", status.Capabilities, c.capName, c.live, other)
			}
			for _, m := range []struct{ method, params string }{
				{"service.list", `{}`},
				{"service.restart", `{"name":"atelier"}`},
				{"service.logs", `{"name":"atelier"}`},
			} {
				_, err := call(t, e.c, m.method, m.params)
				if c.live {
					if err != nil && err.Data.Code == rpc.CodeNotSupported {
						t.Errorf("%s = %v", m.method, err)
					}
					continue
				}
				wantCode(t, err, rpc.CodeNotSupported)
			}
			if !c.live {
				for _, call := range runner.Calls() {
					if call != probeCall(c.platform) {
						t.Errorf("ran %q", call)
					}
				}
			}
		})
	}
}
