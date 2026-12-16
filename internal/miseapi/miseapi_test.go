package miseapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/command"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/miseapi"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testclient"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
)

const (
	misePath = "/fake/mise"
	home     = "/home/me"
)

// outdatedJSON is `mise outdated --json` listing tools, each as
// name=current=latest.
func outdatedJSON(tools ...string) string {
	var entries []string
	for _, tool := range tools {
		f := strings.Split(tool, "=")
		entries = append(entries, fmt.Sprintf(`%q:{"name":%q,"requested":"latest","current":%q,"bump":null,"latest":%q,"source":{"type":"mise.toml","path":"/home/me/.config/mise/config.toml"}}`, f[0], f[0], f[1], f[2]))
	}
	return "{" + strings.Join(entries, ",") + "}"
}

func inventory(tools ...string) string {
	var entries []string
	for _, tool := range tools {
		name, version, _ := strings.Cut(tool, "=")
		entries = append(entries, fmt.Sprintf(`%q:[{"requested_version":"latest","version":%q,"installed":true,"active":true}]`, name, version))
	}
	return "{" + strings.Join(entries, ",") + "}"
}

// fakeMise is a scripted mise. It never runs a program.
type fakeMise struct {
	mu sync.Mutex
	// outdated are mise outdated's answers in turn; the last repeats.
	outdated      []string
	before, after string
	// upgrade is what mise upgrade writes, and how it ends.
	stdout, stderr []string
	err            error
	// block, when set, holds mise upgrade until it's closed or ctx is done.
	block chan struct{}
	// holdReread holds reading the outdated tools after an upgrade until
	// ctx is done.
	holdReread bool
	// hold, when set, holds mise outdated until it's closed.
	hold chan struct{}
	// readErr, when set, is how mise outdated fails.
	readErr  error
	upgraded bool
	calls    []string
}

func (f *fakeMise) runner(o *job.Job) command.Runner { return fakeRunner{f, o} }

func (f *fakeMise) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *fakeMise) record(name string, args []string) string {
	line := strings.Join(append([]string{name}, args...), " ")
	f.mu.Lock()
	f.calls = append(f.calls, line)
	f.mu.Unlock()
	return line
}

type fakeRunner struct {
	*fakeMise
	o *job.Job
}

func (r fakeRunner) Run(ctx context.Context, name string, args ...string) error {
	f, o := r.fakeMise, r.o
	f.record(name, args)
	if o == nil {
		return errors.New("mise upgrade ran outside a job")
	}
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	f.upgraded = true
	f.mu.Unlock()
	for _, out := range []struct {
		stream job.Stream
		lines  []string
	}{{job.Stdout, f.stdout}, {job.Stderr, f.stderr}} {
		w := o.Writer(out.stream)
		for _, l := range out.lines {
			fmt.Fprintln(w, l)
		}
		w.Close()
	}
	return f.err
}

func (r fakeRunner) Output(ctx context.Context, name string, args ...string) (string, error) {
	f := r.fakeMise
	f.record(name, args)
	if f.hold != nil {
		<-f.hold
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.readErr != nil {
		return "", f.readErr
	}
	if f.holdReread && f.upgraded {
		f.mu.Unlock()
		<-ctx.Done()
		f.mu.Lock()
		return "", ctx.Err()
	}
	if slices.Contains(args, "ls") {
		if f.upgraded && f.after != "" {
			return f.after, nil
		}
		if f.before != "" {
			return f.before, nil
		}
		return inventory("node=26.13.1"), nil
	}
	if len(f.outdated) == 0 {
		return "", errors.New("the fake mise has no answer")
	}
	out := f.outdated[0]
	if len(f.outdated) > 1 {
		f.outdated = f.outdated[1:]
	}
	return out, nil
}

func found() (string, error) { return misePath, nil }

// start serves tools.* for a user whose home is /home/me.
func start(t *testing.T, cfg miseapi.Config) *client.Client {
	t.Helper()
	_, c := startIn(t, home, cfg)
	return c
}

// startIn serves tools.* for a user whose home is homeDir.
func startIn(t *testing.T, homeDir string, cfg miseapi.Config) (*testserver.Server, *client.Client) {
	t.Helper()
	ts := testserver.Start(t)
	cfg.Home = homeDir
	miseapi.Register(ts.Server, cfg)
	return ts, testclient.New(t, ts)
}

// startUpgrade starts tools.update, and returns its job_id.
func startUpgrade(t *testing.T, c *client.Client, params string) string {
	t.Helper()
	return testclient.StartJob(t, c, "tools.update", params)
}

func TestCapabilityGating(t *testing.T) {
	for _, available := range []bool{false, true} {
		t.Run(fmt.Sprint(available), func(t *testing.T) {
			fake := &fakeMise{outdated: []string{"{}"}}
			find := found
			if !available {
				find = func() (string, error) { return "", errors.New("no mise here") }
			}
			c := start(t, miseapi.Config{Find: find, Runner: fake.runner})

			res, e := testclient.Call(t, c, "server.status", "")
			if e != nil {
				t.Fatal(e)
			}
			var status struct{ Capabilities []string }
			json.Unmarshal(res, &status)
			if got := slices.Contains(status.Capabilities, "mise"); got != available {
				t.Errorf("capabilities %v, want mise listed: %v", status.Capabilities, available)
			}
			for _, method := range []string{"tools.status", "tools.update"} {
				res, e := testclient.Call(t, c, method, "{}")
				if !available {
					if e == nil || e.Data.Code != rpc.CodeNotSupported {
						t.Errorf("%s without mise = %s, %v; want not_supported", method, res, e)
					}
					continue
				}
				if e != nil {
					t.Fatalf("%s with mise = %v", method, e)
				}
				if method == "tools.update" {
					var snap job.Snapshot
					json.Unmarshal(res, &snap)
					testclient.Wait(t, c, snap.JobID)
				}
			}
			if !available && len(fake.Calls()) != 0 {
				t.Errorf("mise ran without the capability: %v", fake.Calls())
			}
		})
	}
}

func TestStatus(t *testing.T) {
	fake := &fakeMise{before: inventory("node=26.13.1", "claude=2.1.332"), outdated: []string{outdatedJSON("node=26.13.1=26.14.0", "claude=2.1.332=2.1.334")}}
	c := start(t, miseapi.Config{Find: found, Runner: fake.runner})
	res, e := testclient.Call(t, c, "tools.status", `{"tools":["node","claude@latest"]}`)
	if e != nil {
		t.Fatal(e)
	}
	want := `{"tools":[{"name":"claude","requested":"latest","current":"2.1.332","allowed":"2.1.334","latest":"2.1.334"},{"name":"node","requested":"latest","current":"26.13.1","allowed":"26.14.0","latest":"26.14.0"}]}`
	if string(res) != want {
		t.Errorf("tools.status = %s\nwant %s", res, want)
	}
	wantCalls := []string{misePath + " --cd /home/me ls --global --json", misePath + " --cd /home/me outdated --json --global -- claude node"}
	if got := fake.Calls(); !slices.Equal(got, wantCalls) {
		t.Errorf("mise ran %q, want %q", got, wantCalls)
	}

	fake.mu.Lock()
	fake.outdated = []string{"{}"}
	fake.before = "{}"
	fake.mu.Unlock()
	if res, e := testclient.Call(t, c, "tools.status", ""); e != nil || string(res) != `{"tools":[]}` {
		t.Errorf("tools.status up to date = %s, %v", res, e)
	}
}

// TestNoHome runs mise from PATH, where the server runs, when the home
// directory is relative, rather than probing or changing into a bad home.
func TestNoHome(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "mise"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	fake := &fakeMise{outdated: []string{"{}"}}
	_, c := startIn(t, "relative/home", miseapi.Config{Runner: fake.runner})
	if _, e := testclient.Call(t, c, "tools.status", ""); e != nil {
		t.Fatal(e)
	}
	want := []string{filepath.Join(bin, "mise") + " ls --global --json", filepath.Join(bin, "mise") + " outdated --json --global"}
	if got := fake.Calls(); !slices.Equal(got, want) {
		t.Errorf("mise ran %q, want %q", got, want)
	}
}

func TestBadToolNames(t *testing.T) {
	fake := &fakeMise{outdated: []string{"{}"}}
	c := start(t, miseapi.Config{Find: found, Runner: fake.runner})
	for _, method := range []string{"tools.status", "tools.update"} {
		for _, tool := range []string{"--bump", "-y", "node; rm -rf ~", "", "$(id)"} {
			params, _ := json.Marshal(miseapi.Params{Tools: []string{"node", tool}})
			_, e := testclient.Call(t, c, method, string(params))
			if e == nil || e.Data.Code != rpc.CodeBadRequest || e.Data.Field != "tools" {
				t.Errorf("%s %s = %v, want bad_request on tools", method, params, e)
			}
		}
		if _, e := testclient.Call(t, c, method, `{"tools":[]}`); e == nil || e.Data.Code != rpc.CodeBadRequest {
			t.Errorf("%s with empty tools = %v, want bad_request", method, e)
		}
		if _, e := testclient.Call(t, c, method, `{"tools":"node"}`); e == nil || e.Data.Code != rpc.CodeBadRequest {
			t.Errorf("%s with tools a string = %v, want bad_request", method, e)
		}
		if _, e := testclient.Call(t, c, method, `{"yes":true}`); e == nil || e.Data.Code != rpc.CodeBadRequest {
			t.Errorf("%s with an unknown param = %v, want bad_request", method, e)
		}
	}
	if calls := fake.Calls(); len(calls) != 0 {
		t.Errorf("mise ran for bad params: %q", calls)
	}
}

func TestUpgradeStreams(t *testing.T) {
	fake := &fakeMise{
		before: inventory("neovim=0.12.6", "node=26.13.1", "rex=0.1.0"),
		after:  inventory("neovim=0.12.7", "node=26.14.1", "rex=0.2.0"),
		outdated: []string{
			outdatedJSON("neovim=0.12.6=0.12.7", "node=26.13.1=26.14.0", "rex=0.1.0=1.0.0"),
			outdatedJSON("rex=0.2.0=1.0.0"),
		},
		stdout: []string{"mise neovim@0.12.7 ✓ installed", "mise node@26.14.0 ✓ installed"},
		stderr: []string{"mise WARN rex: partial upgrade"},
	}
	c := start(t, miseapi.Config{Find: found, Runner: fake.runner})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, err := c.Subscribe(ctx, []string{"job.*"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	id := startUpgrade(t, c, `{}`)
	var logs []string
	var done job.Event
	for done.Kind != job.EventDone {
		ev, err := stream.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var data job.Event
		if err := json.Unmarshal(ev.Data, &data); err != nil || ev.Topic != data.Topic() || data.JobID != id {
			t.Fatalf("event %s %s", ev.Topic, ev.Data)
		}
		switch data.Kind {
		case job.EventLog:
			if ev.Topic != job.LogTopic {
				t.Errorf("a log line on %s", ev.Topic)
			}
			logs = append(logs, string(data.Stream)+": "+data.Line)
		case job.EventDone:
			if ev.Topic != job.Topic {
				t.Errorf("done on %s", ev.Topic)
			}
			done = data
		}
	}
	wantLogs := []string{
		"stdout: mise neovim@0.12.7 ✓ installed",
		"stdout: mise node@26.14.0 ✓ installed",
		"stderr: mise WARN rex: partial upgrade",
	}
	if strings.Join(logs, "\n") != strings.Join(wantLogs, "\n") {
		t.Errorf("logs:\n%s\nwant:\n%s", strings.Join(logs, "\n"), strings.Join(wantLogs, "\n"))
	}
	var result miseapi.Result
	if err := json.Unmarshal(done.Result, &result); err != nil || done.State != job.Failed || done.Error == nil ||
		len(result.Upgraded) != 3 || result.Upgraded[1].To != "26.14.1" || result.Upgraded[2].To != "0.2.0" ||
		result.Outdated == nil || len(*result.Outdated) != 1 || (*result.Outdated)[0].Name != "rex" {
		t.Errorf("done = %s %s %+v", done.State, done.Result, done.Error)
	}
	wantCalls := []string{
		misePath + " --cd /home/me ls --global --json",
		misePath + " --cd /home/me outdated --json --global",
		misePath + " --cd /home/me --yes upgrade --global -- neovim node rex",
		misePath + " --cd /home/me ls --global --json",
		misePath + " --cd /home/me outdated --json --global",
	}
	if got := fake.Calls(); !slices.Equal(got, wantCalls) {
		t.Errorf("mise ran %q, want %q", got, wantCalls)
	}
}

func TestUpgradeFails(t *testing.T) {
	fake := &fakeMise{
		outdated: []string{outdatedJSON("node=26.13.1=26.14.0")},
		stderr:   []string{"mise ERROR failed to install node@26.14.0"},
		err:      errors.New("mise upgrade: exit status 1: mise ERROR failed to install node@26.14.0"),
	}
	c := start(t, miseapi.Config{Find: found, Runner: fake.runner})
	snap := testclient.Wait(t, c, startUpgrade(t, c, `{"tools":["node"]}`))
	if snap.State != job.Failed || snap.Error == nil || !strings.Contains(snap.Error.Message, "failed to install node@26.14.0") || !strings.Contains(string(snap.Result), `"unchanged":[{"name":"node"`) {
		t.Errorf("job = %+v, want failed with mise's error", snap)
	}
	if got := fake.Calls(); len(got) != 5 || got[2] != misePath+" --cd /home/me --yes upgrade --global -- node" {
		t.Errorf("mise ran %q, want a readback after a failed upgrade", got)
	}
}

func TestOneUpgradeAtATime(t *testing.T) {
	fake := &fakeMise{outdated: []string{outdatedJSON("node=26.13.1=26.14.0")}, block: make(chan struct{})}
	c := start(t, miseapi.Config{Find: found, Runner: fake.runner})
	id := startUpgrade(t, c, "{}")
	testutil.WaitFor(t, 5*time.Second, func() bool { return len(fake.Calls()) >= 3 })

	_, e := testclient.Call(t, c, "tools.update", `{"tools":["node"]}`)
	if e == nil || e.Data.Code != rpc.CodeUnavailable || !strings.Contains(e.Message, id) {
		t.Errorf("a second upgrade = %v, want unavailable naming %s", e, id)
	}
	// Reading isn't held up.
	if _, e := testclient.Call(t, c, "tools.status", ""); e != nil {
		t.Errorf("tools.status during an upgrade = %v", e)
	}
	close(fake.block)
	if snap := testclient.Wait(t, c, id); snap.State != job.Failed || !strings.Contains(string(snap.Result), `"unchanged":[{"name":"node"`) {
		t.Fatalf("job = %+v", snap)
	}
	testclient.Wait(t, c, startUpgrade(t, c, "{}"))
}

func TestUpgradeCanceled(t *testing.T) {
	fake := &fakeMise{
		outdated: []string{outdatedJSON("node=26.13.1=26.14.0"), "{}"},
		after:    inventory("node=26.14.0"),
		block:    make(chan struct{}),
	}
	c := start(t, miseapi.Config{Find: found, Runner: fake.runner})
	id := startUpgrade(t, c, "{}")
	testutil.WaitFor(t, 5*time.Second, func() bool { return len(fake.Calls()) >= 3 })
	// The installation changed before the process received cancellation.
	fake.mu.Lock()
	fake.upgraded = true
	fake.mu.Unlock()
	res, e := testclient.Call(t, c, "job.cancel", `{"job_id":"`+id+`"}`)
	if e != nil {
		t.Fatal(e)
	}
	var snap job.Snapshot
	json.Unmarshal(res, &snap)
	var result miseapi.Result
	if snap.State != job.Canceled || json.Unmarshal(snap.Result, &result) != nil ||
		!result.Attempted || len(result.Upgraded) != 1 || result.Upgraded[0].To != "26.14.0" ||
		result.Outdated == nil || len(*result.Outdated) != 0 {
		t.Errorf("job.cancel = %s, want canceled with verified change", res)
	}
	// The lock is free again.
	close(fake.block)
	testclient.Wait(t, c, startUpgrade(t, c, "{}"))
}

// TestShutdownDuringReread shuts the server down while it reads the tools
// after an upgrade: the read stops, so shutting down doesn't wait on it.
func TestShutdownDuringReread(t *testing.T) {
	fake := &fakeMise{outdated: []string{outdatedJSON("node=26.13.1=26.14.0")}, holdReread: true}
	ts, c := startIn(t, home, miseapi.Config{Find: found, Runner: fake.runner})
	id := startUpgrade(t, c, "{}")
	testutil.WaitFor(t, 5*time.Second, func() bool { return len(fake.Calls()) >= 4 })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	begin := time.Now()
	if err := ts.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown during the reread = %v", err)
	}
	if took := time.Since(begin); took > 2*time.Second {
		t.Errorf("Shutdown took %v, want it prompt", took)
	}
	if snap, err := ts.Jobs().Get(id, false); err != nil || snap.State == job.Running {
		t.Errorf("job after shutdown = %+v, %v; want it done", snap, err)
	}
}

// TestRealProgram runs the default runner against a stand-in mise script,
// so the arguments and output go through a real program.
func TestRealProgram(t *testing.T) {
	t.Setenv("MISE_CONFIG_DIR", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	dir := testutil.SymlinkHome(t)
	state := filepath.Join(dir, "upgraded")
	fail := filepath.Join(dir, "fail")
	script := filepath.Join(dir, "mise")
	err := os.WriteFile(script, []byte(`#!/bin/sh
test "$MISE_CONFIG_DIR" = "$(cd "$2" && pwd -P)/.config/mise" || exit 41
case "$*" in
*" ls --global --json")
	if [ -e "`+state+`" ]; then echo '`+inventory("node=26.14.0")+`'; else echo '`+inventory("node=26.13.1", "go=1.27")+`'; fi ;;
*" outdated --json"*)
	if [ -e "`+state+`" ]; then echo '{}'; else echo '`+outdatedJSON("node=26.13.1=26.14.0")+`'; fi ;;
*" --yes upgrade --global -- node")
	if [ -e "`+fail+`" ]; then echo "unexpected: $*" >&2; exit 2; fi
	echo "mise node@26.14.0 installing"
	echo "mise node@26.14.0 ✓ installed" >&2
	touch "`+state+`" ;;
*) echo "unexpected: $*" >&2; exit 2 ;;
esac
`), 0o755)
	if err != nil {
		t.Fatal(err)
	}
	_, c := startIn(t, dir, miseapi.Config{Find: func() (string, error) { return script, nil }})

	res, e := testclient.Call(t, c, "tools.status", "")
	if e != nil || !strings.Contains(string(res), `"name":"node"`) {
		t.Fatalf("tools.status = %s, %v", res, e)
	}
	id := startUpgrade(t, c, `{"tools":["node"]}`)
	snap := testclient.Wait(t, c, id)
	if snap.State != job.Succeeded || string(snap.Result) != `{"attempted":true,"upgraded":[{"name":"node","from":"26.13.1","to":"26.14.0","requested_before":"latest","requested_after":"latest"}],"unchanged":[],"unverified":[],"outdated":[]}` {
		t.Fatalf("job = %s %s %+v", snap.State, snap.Result, snap.Error)
	}
	res, e = testclient.Call(t, c, "job.get", `{"job_id":"`+id+`","include_logs":true}`)
	if e != nil {
		t.Fatal(e)
	}
	var got job.Snapshot
	json.Unmarshal(res, &got)
	var lines []string
	for _, l := range got.Logs {
		lines = append(lines, string(l.Stream)+": "+l.Line)
	}
	want := []string{
		"info: $ mise --cd " + dir + " --yes upgrade --global -- node",
		"stdout: mise node@26.14.0 installing",
		"stderr: mise node@26.14.0 ✓ installed",
	}
	// stdout and stderr are read concurrently, so only the command line's
	// position is fixed; the program's lines may arrive in either order.
	if len(lines) == 0 || lines[0] != want[0] {
		t.Errorf("logs %q, want %q first", lines, want[0])
	} else if rest := slices.Sorted(slices.Values(lines[1:])); !slices.Equal(rest, slices.Sorted(slices.Values(want[1:]))) {
		t.Errorf("logs %q, want %q", lines, want)
	}

	// A failing mise fails the job as unavailable, with its last stderr
	// line; go, which isn't outdated, isn't asked about.
	os.Remove(state)
	if err := os.WriteFile(fail, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	snap = testclient.Wait(t, c, startUpgrade(t, c, `{"tools":["node","go"]}`))
	if snap.State != job.Failed || snap.Error == nil || snap.Error.Code != rpc.CodeUnavailable || !strings.Contains(snap.Error.Message, "exit status 2: unexpected: --cd "+dir+" --yes upgrade --global -- node") {
		t.Errorf("job = %+v, want failed as unavailable with exit status 2", snap)
	}
}

func TestUnknownSelectorRejectsEntireSelection(t *testing.T) {
	for _, tc := range []struct{ params, missing string }{
		{`{"tools":["uv"]}`, "uv"},
		{`{"tools":["node@27"]}`, "node@27"},
		{`{"tools":["node","node@27"]}`, "node@27"},
		{`{"tools":["uv","node@latest"]}`, "uv"},
	} {
		fake := &fakeMise{outdated: []string{outdatedJSON("node=26.13.1=26.14.0")}}
		c := start(t, miseapi.Config{Find: found, Runner: fake.runner})
		_, e := testclient.Call(t, c, "tools.status", tc.params)
		if e == nil || e.Data.Code != rpc.CodeNotFound || e.Data.Field != "tools" || !strings.Contains(e.Message, tc.missing) {
			t.Errorf("status %s = %v", tc.params, e)
		}
		snap := testclient.Wait(t, c, startUpgrade(t, c, tc.params))
		if snap.State != job.Failed || snap.Error == nil || snap.Error.Code != rpc.CodeNotFound || snap.Error.Field != "tools" || !strings.Contains(snap.Error.Message, tc.missing) || snap.Result != nil {
			t.Errorf("upgrade %s = %s %+v %s", tc.params, snap.State, snap.Error, snap.Result)
		}
		ls := misePath + " --cd /home/me ls --global --json"
		if calls := fake.Calls(); !slices.Equal(calls, []string{ls, ls}) {
			t.Errorf("%s ran %q, want just two inventory reads", tc.params, calls)
		}
	}
}

func TestNothingToUpgrade(t *testing.T) {
	fake := &fakeMise{before: inventory("uv=1"), outdated: []string{"{}"}}
	c := start(t, miseapi.Config{Find: found, Runner: fake.runner})
	snap := testclient.Wait(t, c, startUpgrade(t, c, `{"tools":["uv"]}`))
	if snap.State != job.Succeeded || string(snap.Result) != `{"attempted":false,"upgraded":[],"unchanged":[{"name":"uv","requested":"latest","current":"1"}],"unverified":[],"outdated":[]}` {
		t.Errorf("job = %s %s %+v, want verified no-op", snap.State, snap.Result, snap.Error)
	}
	if got, want := fake.Calls(), []string{misePath + " --cd /home/me ls --global --json", misePath + " --cd /home/me outdated --json --global -- uv"}; !slices.Equal(got, want) {
		t.Errorf("mise ran %q, want %q", got, want)
	}

	// Of the tools asked about, only the outdated ones are upgraded.
	fake = &fakeMise{before: inventory("node=26.13.1", "uv=1"), after: inventory("node=26.14.0", "uv=1"), outdated: []string{outdatedJSON("node=26.13.1=26.14.0"), "{}"}}
	c = start(t, miseapi.Config{Find: found, Runner: fake.runner})
	snap = testclient.Wait(t, c, startUpgrade(t, c, `{"tools":["node@latest","uv"]}`))
	if snap.State != job.Succeeded {
		t.Errorf("job = %+v", snap)
	}
	if got := fake.Calls(); len(got) != 5 || got[2] != misePath+" --cd /home/me --yes upgrade --global -- node" {
		t.Errorf("mise ran %q, want only the configured node request upgraded", got)
	}
}

func TestSelectionDisappearsOnReadback(t *testing.T) {
	fake := &fakeMise{before: inventory("node=26.13.1", "uv=1"), after: inventory("node=26.14.1"), outdated: []string{outdatedJSON("node=26.13.1=26.14.0"), "{}"}}
	c := start(t, miseapi.Config{Find: found, Runner: fake.runner})
	snap := testclient.Wait(t, c, startUpgrade(t, c, `{"tools":["node","uv"]}`))
	var result miseapi.Result
	if json.Unmarshal(snap.Result, &result) != nil || snap.State != job.Failed || snap.Error == nil || snap.Error.Code != rpc.CodeUnavailable ||
		!result.Attempted || len(result.Upgraded) != 1 || result.Upgraded[0].To != "26.14.1" || len(result.Unverified) != 1 || result.Unverified[0].Name != "uv" || result.Outdated != nil || result.VerificationError == "" {
		t.Fatalf("readback %s %+v %s", snap.State, snap.Error, snap.Result)
	}
}

// TestReadFails reports mise failing as unavailable, with its message, and
// mise gone since it was found drops the capability at once.
func TestReadFails(t *testing.T) {
	fake := &fakeMise{readErr: errors.New("mise outdated: mise ERROR invalid config")}
	gone := false
	var mu sync.Mutex
	find := func() (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if gone {
			return "", errors.New("no mise here")
		}
		return misePath, nil
	}
	c := start(t, miseapi.Config{Find: find, Runner: fake.runner})
	_, e := testclient.Call(t, c, "tools.status", "")
	if e == nil || e.Data.Code != rpc.CodeUnavailable || !strings.Contains(e.Message, "invalid config") {
		t.Errorf("tools.status = %v, want unavailable with mise's message", e)
	}

	fake.mu.Lock()
	fake.readErr = fmt.Errorf("mise outdated: %w", exec.ErrNotFound)
	fake.mu.Unlock()
	mu.Lock()
	gone = true
	mu.Unlock()
	// The capability's check was kept, so the call reaches mise, which is
	// gone; the next call is not_supported.
	if _, e := testclient.Call(t, c, "tools.status", ""); e == nil || e.Data.Code != rpc.CodeUnavailable {
		t.Errorf("tools.status with mise gone = %v, want unavailable", e)
	}
	if _, e := testclient.Call(t, c, "tools.status", ""); e == nil || e.Data.Code != rpc.CodeNotSupported {
		t.Errorf("tools.status after = %v, want not_supported", e)
	}
}

// TestStatusShared shares one read of mise between identical calls.
func TestStatusShared(t *testing.T) {
	fake := &fakeMise{outdated: []string{outdatedJSON("node=26.13.1=26.14.0")}, hold: make(chan struct{})}
	c := start(t, miseapi.Config{Find: found, Runner: fake.runner})
	var wg sync.WaitGroup
	results := make([]string, 3)
	for i := range results {
		wg.Go(func() {
			res, e := testclient.Call(t, c, "tools.status", `{"tools":["node"]}`)
			if e != nil {
				t.Error(e)
			}
			results[i] = string(res)
		})
	}
	testutil.WaitFor(t, 5*time.Second, func() bool { return len(fake.Calls()) >= 1 })
	time.Sleep(200 * time.Millisecond) // let the other calls join the read
	close(fake.hold)
	wg.Wait()
	if n := len(fake.Calls()); n != 2 {
		t.Errorf("mise ran %d times for identical calls, want one inventory and one outdated check", n)
	}
	for _, res := range results {
		if !strings.Contains(res, `"name":"node"`) {
			t.Errorf("tools.status = %s", res)
		}
	}
}

func TestStatusPanicReleasesRead(t *testing.T) {
	fake := &fakeMise{outdated: []string{"{}"}}
	var first sync.Once
	c := start(t, miseapi.Config{Find: found, Runner: func(o *job.Job) command.Runner {
		first.Do(func() { panic("runner initialization failed") })
		return fake.runner(o)
	}})
	const params = `{"tools":["node"]}`
	if _, e := testclient.Call(t, c, "tools.status", params); e == nil || e.Data.Code != rpc.CodeInternal {
		t.Fatalf("panicking read = %v, want internal", e)
	}
	// The same key must start a fresh read after the failed one.
	if res, e := testclient.Call(t, c, "tools.status", params); e != nil || !strings.Contains(string(res), `"name":"node"`) {
		t.Fatalf("next read = %s %v", res, e)
	}
}

func TestVerificationGaps(t *testing.T) {
	for _, tc := range []struct {
		name, after, outdated string
		verified              bool
	}{
		{"inventory malformed", "not json", "{}", false},
		{"inventory absent", "null", "{}", false},
		{"inactive after install", `{"node":[{"version":"26.14.1","requested_version":"latest","installed":true,"active":false}]}`, "{}", false},
		{"tool disappeared", "{}", "{}", false},
		{"outdated blank", inventory("node=26.14.1"), "", true},
		{"outdated null", inventory("node=26.14.1"), "null", true},
		{"outdated malformed", inventory("node=26.14.1"), "not json", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeMise{outdated: []string{outdatedJSON("node=26.13.1=26.14.0"), tc.outdated}, after: tc.after}
			c := start(t, miseapi.Config{Find: found, Runner: fake.runner})
			snap := testclient.Wait(t, c, startUpgrade(t, c, `{"tools":["node"]}`))
			var result miseapi.Result
			if err := json.Unmarshal(snap.Result, &result); err != nil || snap.State != job.Failed || result.VerificationError == "" || result.Outdated != nil || strings.Contains(string(snap.Result), `"outdated":`) ||
				(len(result.Upgraded) == 1) != tc.verified || (len(result.Unverified) == 1) == tc.verified {
				t.Fatalf("job %s %s %+v", snap.State, snap.Result, snap.Error)
			}
		})
	}
}

func TestUpgradeOnlyGlobalRequests(t *testing.T) {
	fake := &fakeMise{outdated: []string{outdatedJSON("node=26.13.1=26.14.0", "skill:demo=1=2"), "{}"}, after: inventory("node=26.14.1")}
	c := start(t, miseapi.Config{Find: found, Runner: fake.runner})
	if snap := testclient.Wait(t, c, startUpgrade(t, c, "{}")); snap.State != job.Succeeded {
		t.Fatalf("unfiltered: %+v", snap)
	}
	var changes []string
	for _, call := range fake.Calls() {
		if strings.Contains(call, " upgrade ") {
			changes = append(changes, call)
		}
	}
	if !slices.Equal(changes, []string{misePath + " --cd /home/me --yes upgrade --global -- node"}) {
		t.Fatalf("upgrades %v", changes)
	}
}

func TestTargetedInventory(t *testing.T) {
	for _, tc := range []struct{ name, selector string }{
		{"node", "node"},
		{"node", "node@latest"},
		{"npm:@org/tool", "npm:@org/tool"},
		{"npm:@org/tool", "npm:@org/tool@latest"},
	} {
		t.Run(tc.selector, func(t *testing.T) {
			// Other requests can be incomplete both before and after mise runs.
			const unrelated = `"empty":[],"inactive":[{"version":"1","requested_version":"latest","installed":true,"active":false}],"incomplete":[{"version":"1","installed":true,"active":true}]`
			withBrokenRows := func(version string) string {
				return "{" + unrelated + "," + inventory(tc.name + "=" + version)[1:]
			}
			update := outdatedJSON(tc.name + "=1=2")
			fake := &fakeMise{before: withBrokenRows("1"), after: withBrokenRows("2"), outdated: []string{update, update, "{}"}}
			c := start(t, miseapi.Config{Find: found, Runner: fake.runner})
			params := fmt.Sprintf(`{"tools":[%q]}`, tc.selector)
			raw, e := testclient.Call(t, c, "tools.status", params)
			var st miseapi.Report
			if e != nil || json.Unmarshal(raw, &st) != nil || len(st.Tools) != 1 || st.Tools[0].Name != tc.name || st.Tools[0].Allowed != "2" {
				t.Errorf("targeted status %s %v", raw, e)
			}
			snap := testclient.Wait(t, c, startUpgrade(t, c, params))
			var res miseapi.Result
			if snap.State != job.Succeeded || json.Unmarshal(snap.Result, &res) != nil || len(res.Upgraded) != 1 || res.Upgraded[0].Name != tc.name || res.Upgraded[0].To != "2" || res.Outdated == nil || len(*res.Outdated) != 0 {
				t.Errorf("targeted upgrade %s %s %+v", snap.State, snap.Result, snap.Error)
			}
			ls := misePath + " --cd /home/me ls --global --json"
			check := misePath + " --cd /home/me outdated --json --global -- " + tc.name
			run := misePath + " --cd /home/me --yes upgrade --global -- " + tc.name
			if calls := fake.Calls(); !slices.Equal(calls, []string{ls, check, ls, check, run, ls, check}) {
				t.Errorf("mise calls %v", calls)
			}
		})
	}
}

// A qualified selector must not broaden to another request for the same
// tool. A malformed inventory is never a successful empty selection.
func TestInvalidSelectedInventory(t *testing.T) {
	const mixed = `{"node":[{"version":"20","requested_version":"20","installed":true,"active":false}],"go":[{"version":"1","requested_version":"latest","installed":true,"active":true}]}`
	for _, tc := range []struct{ before, params string }{
		{`{"node":[]}`, `{"tools":["node@20"]}`},
		{mixed, `{"tools":["node"]}`},
		{mixed, `{"tools":["go","node@20"]}`},
		{mixed, "{}"},
		{`{"node":[{"version":"20","installed":true,"active":true}]}`, `{"tools":["node@20"]}`},
		{`{"node":[]}`, "{}"},
		{`{"other":`, `{"tools":["node"]}`},
		{`null`, `{"tools":["node"]}`},
		{`[]`, `{"tools":["node"]}`},
	} {
		fake := &fakeMise{before: tc.before}
		c := start(t, miseapi.Config{Find: found, Runner: fake.runner})
		if _, e := testclient.Call(t, c, "tools.status", tc.params); e == nil || e.Data.Code != rpc.CodeUnavailable {
			t.Errorf("status %s with %s = %v", tc.params, tc.before, e)
		}
		snap := testclient.Wait(t, c, startUpgrade(t, c, tc.params))
		ls := misePath + " --cd /home/me ls --global --json"
		if snap.State != job.Failed || snap.Error == nil || snap.Error.Code != rpc.CodeUnavailable || !slices.Equal(fake.Calls(), []string{ls, ls}) {
			t.Errorf("upgrade %s with %s: %+v, calls %v", tc.params, tc.before, snap, fake.Calls())
		}
	}
}

func TestMultipleGlobalRequests(t *testing.T) {
	const inventory = `{"node":[{"requested_version":"20","version":"20.1","installed":true,"active":true},{"requested_version":"22","version":"22.1","installed":true,"active":true}],"go":[{"version":"1","requested_version":"latest","installed":true,"active":true}]}`
	for _, tc := range []struct {
		params string
		count  int
	}{
		{"{}", 3}, {`{"tools":["node"]}`, 2}, {`{"tools":["node@20"]}`, 1},
	} {
		fake := &fakeMise{before: inventory, outdated: []string{outdatedJSON("go=1=2")}}
		ts, c := startIn(t, home, miseapi.Config{Find: found, Runner: fake.runner})
		raw, err := testclient.Call(t, c, "tools.status", tc.params)
		var report miseapi.Report
		if err != nil || json.Unmarshal(raw, &report) != nil || len(report.Tools) != tc.count {
			t.Errorf("status %s: %s %v", tc.params, raw, err)
		} else {
			for _, row := range report.Tools {
				if row.Name == "node" && (row.Allowed != "" || !strings.Contains(row.Note, "multiple") || string(row.Current) != row.Requested+".1" || tc.count == 1 && row.Requested != "20") || row.Name == "go" && row.Allowed != "2" {
					t.Error(string(raw))
				}
			}
		}
		guard := miseapi.Guard(ts.HostID(), ts.InstanceID(), miseapi.Status{})
		for _, params := range []string{tc.params, fmt.Sprintf(`{"tools":["node@20"],"guard":%q}`, guard)} {
			snap := testclient.Wait(t, c, startUpgrade(t, c, params))
			if snap.State != job.Failed || snap.Error == nil || snap.Error.Code != rpc.CodeUnavailable || strings.Contains(strings.Join(fake.Calls(), "\n"), " upgrade ") {
				t.Error(snap, fake.Calls())
			}
		}
	}
}

func TestMissingInstallationNote(t *testing.T) {
	fake := &fakeMise{before: `{"go":[{"requested_version":"latest","installed":false}]}`, outdated: []string{outdatedJSON("go==2")}}
	c := start(t, miseapi.Config{Find: found, Runner: fake.runner})
	raw, err := testclient.Call(t, c, "tools.status", "{}")
	var r miseapi.Report
	if err != nil || json.Unmarshal(raw, &r) != nil || len(r.Tools) != 1 || r.Tools[0].Note != "missing installation." || r.Tools[0].Allowed != "2" {
		t.Fatal(err, string(raw))
	}
}
