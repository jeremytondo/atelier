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
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/service"
	"github.com/jeremytondo/atelier/internal/serviceapi"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testclient"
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
	// held are calls that wait for their channel to close before
	// answering.
	held map[string]chan struct{}
}

// hold makes call wait until release, or its context is done.
func (f *fakeRunner) hold(call string) (release func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.held == nil {
		f.held = map[string]chan struct{}{}
	}
	ch := make(chan struct{})
	f.held[call] = ch
	return sync.OnceFunc(func() { close(ch) })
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

func (f *fakeRunner) Output(ctx context.Context, name string, args ...string) (string, error) {
	call := f.record(name, args)
	f.mu.Lock()
	held := f.held[call]
	f.mu.Unlock()
	if held != nil {
		select {
		case <-held:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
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

// self is this process, which atelier's service runs on a fake machine.
var self = os.Getpid()

// machine is a fake machine's services, all installed and running, with
// atelier's service running this server.
func machine(platform service.Platform) *fakeRunner {
	f := &fakeRunner{}
	if platform == service.MacOS {
		for label, pid := range map[string]int{"dev.atelier.server": self, "com.t3tools.t3code.service": 2300} {
			f.reply(printCall(label), fmt.Sprintf("gui/%d/%s = {\n\tstate = running\n\tpid = %d\n}", uid, label, pid), nil)
		}
		return f
	}
	for unit, pid := range map[string]int{"atelier.service": self, "rex.service": 13257, "t3code.service": 2300} {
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
	cfg.Versions = offline(home, cfg.Versions)
	serviceapi.Register(e.ts.Server, cfg)
	e.c = testclient.New(t, e.ts)
	return e
}

func mustCall[T any](t *testing.T, c *client.Client, method, params string) T {
	t.Helper()
	res, e := testclient.Call(t, c, method, params)
	if e != nil {
		t.Fatalf("%s %s = %v", method, params, e)
	}
	var v T
	if err := json.Unmarshal(res, &v); err != nil {
		t.Fatalf("%s returned %s: %v", method, res, err)
	}
	return v
}

func getLogs(t *testing.T, c *client.Client, id string) []string {
	t.Helper()
	snap := mustCall[job.Snapshot](t, c, "job.get", `{"job_id":"`+id+`","include_logs":true}`)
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

// notRunning stands in for a Rex or T3 Code server that isn't running.
func notRunning(context.Context) (string, error) { return "", errors.New("not running") }

// offline fills p's unset probes so they never touch the machine's Rex, T3
// Code or Atelier.app: no server runs, and there's no app.
func offline(home string, p serviceapi.VersionProbes) serviceapi.VersionProbes {
	if p.Rex == nil {
		p.Rex = notRunning
	}
	if p.T3 == nil {
		p.T3 = notRunning
	}
	if p.AppPath == "" {
		p.AppPath = filepath.Join(home, "Applications", "Atelier.app")
	}
	return p
}

func TestList(t *testing.T) {
	since := time.Date(2026, 11, 29, 6, 55, 24, 0, time.UTC)
	want := map[service.Platform][]serviceapi.Service{
		service.Linux: {
			{Name: "atelier", Manager: "systemd", Unit: "atelier.service", State: "active", Active: true, Detail: "running, enabled", PID: self, Since: since},
			{Name: "rex", Manager: "systemd", Unit: "rex.service", State: "failed", Detail: "enabled"},
			{Name: "t3", Manager: "systemd", Unit: "t3code.service", State: "not-found", Detail: "dead"},
		},
		service.MacOS: {
			{Name: "atelier", Manager: "launchd", Unit: "dev.atelier.server", State: "running", Active: true, Detail: fmt.Sprintf("pid %d", self), PID: self},
			{Name: "rex", Manager: "launchd", State: "unsupported", Error: "rex has no service on macOS: Rex.app runs its own server, which Atelier doesn't manage"},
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
				if g := got.Services[i]; !g.Since.Equal(w.Since) || g.Name != w.Name || g.Manager != w.Manager || g.Unit != w.Unit || g.State != w.State || g.Active != w.Active || g.Detail != w.Detail || g.PID != w.PID || g.Error != w.Error {
					t.Errorf("service %d = %+v, want %+v", i, g, w)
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
					_, err := testclient.Call(t, e.c, method, string(params))
					wantCode(t, err, rpc.CodeNotFound)
					if err.Data.Field != "name" {
						t.Errorf("%s %s: field %q, want name", method, params, err.Data.Field)
					}
				}
			}
			_, err := testclient.Call(t, e.c, "service.restart", `{"name":"rex","now":true}`)
			wantCode(t, err, rpc.CodeBadRequest)
			if platform == service.MacOS {
				_, err := testclient.Call(t, e.c, "service.restart", `{"name":"rex"}`)
				wantCode(t, err, rpc.CodeNotSupported)
				_, err = testclient.Call(t, e.c, "service.logs", `{"name":"rex"}`)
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
			id := testclient.StartJob(t, e.c, "service.restart", `{"name":"`+name[platform]+`"}`)
			snap := testclient.Wait(t, e.c, id)
			if snap.State != job.Succeeded {
				t.Fatalf("job = %+v", snap)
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
			_, err := testclient.Call(t, e.c, "service.restart", `{"name":"t3"}`)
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
			id := testclient.StartJob(t, e.c, "service.restart", `{"name":"atelier"}`)
			if n := countCalls(runner, selfRestart[platform]); n != 0 {
				t.Fatalf("restarted before answering")
			}
			// One restart at a time.
			_, err := testclient.Call(t, e.c, "service.restart", `{"name":"atelier"}`)
			wantCode(t, err, rpc.CodeUnavailable)
			if !strings.Contains(err.Message, id) {
				t.Errorf("overlapping restart = %v, want it to name %s", err, id)
			}
			snap := mustCall[job.Snapshot](t, e.c, "job.cancel", `{"job_id":"`+id+`"}`)
			if snap.State != job.Canceled {
				t.Fatalf("job.cancel = %+v, want canceled", snap)
			}
			if n := countCalls(runner, selfRestart[platform]); n != 0 {
				t.Errorf("restarted %d times after cancel", n)
			}
			// Once it has ended, another may start.
			id = testclient.StartJob(t, e.c, "service.restart", `{"name":"atelier"}`)
			mustCall[job.Snapshot](t, e.c, "job.cancel", `{"job_id":"`+id+`"}`)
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
				id := testclient.StartJob(t, e.c, "service.restart", `{"name":"atelier"}`)
				testutil.WaitFor(t, 5*time.Second, func() bool { return countCalls(runner, selfRestart[platform]) == 1 })
				if logs := getLogs(t, e.c, id); len(logs) == 0 || !strings.Contains(logs[0], "instance_id") {
					t.Errorf("logs = %q, want the reconnect note", logs)
				}
				e.ts.Stop(t)
				if snap, err := e.ts.Jobs().Get(id, false); err != nil || snap.Done() {
					t.Fatalf("old process claimed an outcome: %+v %v", snap, err)
				}
				again := testserver.StartWith(t, testserver.Options{Dir: e.ts.Dir, Configure: func(srv *server.Server) {
					serviceapi.Register(srv, serviceapi.Config{Platform: platform, Home: e.home, UID: new(uid), Runner: runner, Versions: offline(e.home, serviceapi.VersionProbes{})})
				}})
				got := testclient.Wait(t, testclient.New(t, again), id)
				v := got.Verification
				if got.State != job.Succeeded || v == nil || v.PreviousInstance != e.ts.InstanceID() || v.Instance != again.InstanceID() || v.ManagedPID != os.Getpid() || countCalls(runner, selfRestart[platform]) != 1 {
					t.Fatalf("replacement job %+v evidence %+v", got, v)
				}
			})
		}
		t.Run(string(platform)+"/outlived", func(t *testing.T) {
			runner := machine(platform)
			runner.reply(selfRestart[platform], "", nil)
			e := startWith(t, runner, serviceapi.Config{Platform: platform, SelfRestartDelay: time.Millisecond, SelfRestartWait: time.Millisecond})
			snap := testclient.Wait(t, e.c, testclient.StartJob(t, e.c, "service.restart", `{"name":"atelier"}`))
			if snap.State != job.Failed || snap.Error == nil || !strings.Contains(snap.Error.Message, "still running") {
				t.Errorf("job = %+v, want failed as still running", snap)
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
	snap := testclient.Wait(t, e.c, testclient.StartJob(t, e.c, "service.restart", `{"name":"t3"}`))
	if snap.State != job.Succeeded || countCalls(runner, bootstrap) != 1 {
		t.Errorf("job = %+v, calls %q; want %q once", snap, runner.Calls(), bootstrap)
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
				id := testclient.StartJob(t, e.c, "service.logs", c.params)
				snap := testclient.Wait(t, e.c, id)
				if snap.State != job.Succeeded {
					t.Fatalf("job = %+v", snap)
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
		_, err := testclient.Call(t, e.c, "service.logs", params)
		if params == `{"name":"rex","lines":-1}` {
			// rex isn't managed on macOS, whatever else is asked.
			wantCode(t, err, rpc.CodeNotSupported)
			continue
		}
		wantCode(t, err, rpc.CodeBadRequest)
	}
	// On macOS, there's no journal to fall back on.
	snap := testclient.Wait(t, e.c, testclient.StartJob(t, e.c, "service.logs", `{"name":"atelier"}`))
	if snap.State != job.Failed || snap.Error == nil || snap.Error.Code != rpc.CodeNotFound {
		t.Errorf("logs without a log file = %+v, want not_found", snap)
	}
}

// TestT3Home finds t3's log where t3.Home says, ignoring a $T3CODE_HOME
// that isn't an absolute path.
func TestT3Home(t *testing.T) {
	t.Setenv("T3CODE_HOME", "relative/t3")
	runner := machine(service.Linux)
	ts := testserver.Start(t)
	home := t.TempDir()
	serviceapi.Register(ts.Server, serviceapi.Config{Platform: service.Linux, Home: home, UID: new(uid), Runner: runner, Versions: offline(home, serviceapi.VersionProbes{})})
	e := env{ts: ts, c: testclient.New(t, ts), runner: runner, home: home}
	path := filepath.Join(e.home, ".t3/userdata/logs/boot-service.log")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	snap := testclient.Wait(t, e.c, testclient.StartJob(t, e.c, "service.logs", `{"name":"t3"}`))
	var res serviceapi.LogsResult
	if err := json.Unmarshal(snap.Result, &res); err != nil || res.Source != path {
		t.Errorf("logs = %+v, want source %s", snap, path)
	}
}

// TestLogsFollow streams lines until job.cancel, on both platforms.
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
			id := testclient.StartJob(t, e.c, "service.logs", `{"name":"`+name[platform]+`","lines":1,"follow":true}`)
			testutil.WaitFor(t, 5*time.Second, func() bool { return len(getLogs(t, e.c, id)) == 3 })
			if logs := getLogs(t, e.c, id); !slices.Equal(logs, []string{"old", "new 1", "new 2"}) {
				t.Errorf("logs = %q", logs)
			}
			if snap := mustCall[job.Snapshot](t, e.c, "job.get", `{"job_id":"`+id+`"}`); snap.State != job.Running {
				t.Fatalf("following job = %+v, want running", snap)
			}
			snap := mustCall[job.Snapshot](t, e.c, "job.cancel", `{"job_id":"`+id+`"}`)
			if snap.State != job.Canceled {
				t.Errorf("job.cancel = %+v, want canceled", snap)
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
				_, err := testclient.Call(t, e.c, m.method, m.params)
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

// TestFollowBounds runs at most 2 follows of a service's log, naming the
// running ones when it refuses another.
func TestFollowBounds(t *testing.T) {
	e := start(t, service.Linux, machine(service.Linux), 0)
	follow := func(name string) string {
		return testclient.StartJob(t, e.c, "service.logs", `{"name":"`+name+`","follow":true}`)
	}
	rex1, rex2 := follow("rex"), follow("rex")
	_, err := testclient.Call(t, e.c, "service.logs", `{"name":"rex","follow":true}`)
	wantCode(t, err, rpc.CodeUnavailable)
	if !strings.Contains(err.Message, rex1) || !strings.Contains(err.Message, rex2) {
		t.Errorf("a third follow of rex = %v, want it to name %s and %s", err, rex1, rex2)
	}
	// Reading without following, or another service's log, isn't held up.
	testclient.Wait(t, e.c, testclient.StartJob(t, e.c, "service.logs", `{"name":"rex"}`))
	follow("t3")
	// Once one ends, another may start.
	mustCall[job.Snapshot](t, e.c, "job.cancel", `{"job_id":"`+rex1+`"}`)
	follow("rex")
}

// TestRestartSelfChecks refuses to restart an atelier service that doesn't
// run this server, and one that would cut running jobs short unless forced.
func TestRestartSelfChecks(t *testing.T) {
	runner := machine(service.Linux)
	runner.reply(selfRestart[service.Linux], "", nil)
	e := start(t, service.Linux, runner, time.Hour)

	// force is only for atelier.
	_, err := testclient.Call(t, e.c, "service.restart", `{"name":"rex","force":true}`)
	wantCode(t, err, rpc.CodeBadRequest)

	// Another job runs; a follow doesn't count.
	release := make(chan struct{})
	defer close(release)
	busy, startErr := e.ts.Jobs().Start("os.update", func(ctx context.Context, _ *job.Job) (any, error) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil, nil
	})
	if startErr != nil {
		t.Fatal(startErr)
	}
	testclient.StartJob(t, e.c, "service.logs", `{"name":"rex","follow":true}`)
	_, err = testclient.Call(t, e.c, "service.restart", `{"name":"atelier"}`)
	wantCode(t, err, rpc.CodeUnavailable)
	if !strings.Contains(err.Message, busy.JobID) || strings.Contains(err.Message, "service.logs") {
		t.Errorf("restarting atelier during %s = %v, want it named, and no follow", busy.JobID, err)
	}
	id := testclient.StartJob(t, e.c, "service.restart", `{"name":"atelier","force":true}`)
	mustCall[job.Snapshot](t, e.c, "job.cancel", `{"job_id":"`+id+`"}`)

	// atelier's service runs another process.
	runner.reply(showCall("atelier.service"), "LoadState=loaded\nActiveState=active\nSubState=running\nUnitFileState=enabled\nMainPID=1\nActiveEnterTimestamp=", nil)
	_, err = testclient.Call(t, e.c, "service.restart", `{"name":"atelier","force":true}`)
	wantCode(t, err, rpc.CodeRefused)
	if n := countCalls(runner, selfRestart[service.Linux]); n != 0 {
		t.Errorf("restarted atelier %d times", n)
	}
}

func TestRestartEvidenceMissingOrWrong(t *testing.T) {
	for _, tc := range []struct {
		name string
		pid  int
		want job.State
	}{
		{"other managed PID", self + 1, job.Failed}, {"no managed PID", 0, job.Unknown}, {"manager unavailable", -1, job.Unknown}, {"same instance", self, job.Unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := machine(service.Linux)
			f.reply(selfRestart[service.Linux], "", nil)
			e := startWith(t, f, serviceapi.Config{Platform: service.Linux, SelfRestartDelay: time.Millisecond, SelfRestartWait: time.Hour})
			id := testclient.StartJob(t, e.c, "service.restart", `{"name":"atelier"}`)
			testutil.WaitFor(t, time.Second, func() bool { return countCalls(f, selfRestart[service.Linux]) == 1 })
			e.ts.Stop(t)
			if tc.pid < 0 {
				f.reply(showCall("atelier.service"), "", errors.New("unavailable"))
			} else {
				f.reply(showCall("atelier.service"), fmt.Sprintf("LoadState=loaded\nActiveState=active\nMainPID=%d", tc.pid), nil)
			}
			next := testserver.StartWith(t, testserver.Options{Dir: e.ts.Dir, Configure: func(s *server.Server) {
				if tc.name == "same instance" {
					path := filepath.Join(e.ts.Dir, "jobs.json")
					b, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, []byte(strings.Replace(string(b), e.ts.InstanceID(), s.InstanceID(), 1)), 0600); err != nil {
						t.Fatal(err)
					}
				}
				serviceapi.Register(s, serviceapi.Config{Platform: service.Linux, Home: e.home, UID: new(uid), Runner: f, Versions: offline(e.home, serviceapi.VersionProbes{})})
			}})
			got := testclient.Wait(t, testclient.New(t, next), id)
			if got.State != tc.want || got.Error == nil || countCalls(f, selfRestart[service.Linux]) != 1 || (tc.want == job.Failed && got.Verification.ManagedPID != tc.pid) {
				t.Fatalf("got %+v evidence %+v", got, got.Verification)
			}
		})
	}
}

func TestPrivateJobStillBlocksRestart(t *testing.T) {
	e := start(t, service.Linux, machine(service.Linux), time.Hour)
	e.ts.Jobs().Restrict("private.job", func(context.Context, json.RawMessage) bool { return false })
	busy, err := e.ts.Jobs().Start("private.job", func(ctx context.Context, _ *job.Job) (any, error) { <-ctx.Done(); return nil, ctx.Err() })
	if err != nil {
		t.Fatal(err)
	}
	_, refusal := testclient.Call(t, e.c, "service.restart", `{"name":"atelier"}`)
	wantCode(t, refusal, rpc.CodeUnavailable)
	if strings.Contains(refusal.Message, busy.JobID) || strings.Contains(refusal.Message, busy.Kind) {
		t.Fatal("exposed private job")
	}
}
