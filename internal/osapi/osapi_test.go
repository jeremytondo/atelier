package osapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/integrations/bootc"
	"github.com/jeremytondo/atelier/internal/op"
	"github.com/jeremytondo/atelier/internal/osapi"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
)

// hostJSON is `bootc status --json` for a machine following channel that
// booted booted, with staged waiting (download-only if downloaded) and
// rollback behind it.
func hostJSON(channel, booted, staged string, downloaded bool, rollback string) string {
	entry := func(version string, downloadOnly bool) string {
		if version == "" {
			return "null"
		}
		return fmt.Sprintf(`{"image":{"image":{"image":"ghcr.io/jeremytondo/atelier-linux:%s"},"version":%q,"imageDigest":"sha256:0123456789abcdef"},"downloadOnly":%v}`, channel, version, downloadOnly)
	}
	return fmt.Sprintf(`{"spec":{"image":{"image":"ghcr.io/jeremytondo/atelier-linux:%s"}},"status":{"booted":%s,"staged":%s,"rollback":%s,"rollbackQueued":false}}`,
		channel, entry(booted, false), entry(staged, downloaded), entry(rollback, false))
}

// step is what the fake bootc does for one command line.
type step struct {
	stdout, stderr []string
	err            error
	// then is the status JSON afterwards, if it changes.
	then string
	// block, when set, holds the command until it's closed.
	block chan struct{}
}

// fakeBootc is a scripted bootc. It never runs a program.
type fakeBootc struct {
	mu        sync.Mutex
	status    string
	statusErr error
	steps     map[string]step
	calls     []string
	// statuses counts bootc status calls.
	statuses int
}

// runner is the fake's osapi.Config.Runner.
func (f *fakeBootc) runner(o *op.Op) bootc.Runner { return fakeRunner{f, o} }

// fakeRunner runs the fake's commands in o.
type fakeRunner struct {
	*fakeBootc
	o *op.Op
}

func (r fakeRunner) Run(ctx context.Context, name string, args ...string) error {
	f, o := r.fakeBootc, r.o
	line := strings.Join(append([]string{name}, args...), " ")
	f.mu.Lock()
	f.calls = append(f.calls, line)
	s, ok := f.steps[line]
	f.mu.Unlock()
	if !ok {
		return fmt.Errorf("%s: the fake bootc has no step for it", line)
	}
	if s.block != nil {
		select {
		case <-s.block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	for _, out := range []struct {
		stream op.Stream
		lines  []string
	}{{op.Stdout, s.stdout}, {op.Stderr, s.stderr}} {
		w := o.Writer(out.stream)
		for _, l := range out.lines {
			fmt.Fprintln(w, l)
		}
		w.Close()
	}
	if s.err != nil {
		return s.err
	}
	if s.then != "" {
		f.mu.Lock()
		f.status = s.then
		f.mu.Unlock()
	}
	return nil
}

func (f *fakeBootc) Output(_ context.Context, name string, args ...string) (string, error) {
	line := strings.Join(append([]string{name}, args...), " ")
	if line != "sudo -n bootc status --json" {
		return "", fmt.Errorf("%s: unexpected", line)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statuses++
	return f.status, f.statusErr
}

func (f *fakeBootc) Statuses() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.statuses
}

func (f *fakeBootc) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// start runs a test server with os.* on the fake, and returns a client for it.
func start(t *testing.T, available bool, fake *fakeBootc) *client.Client {
	t.Helper()
	ts := testserver.Start(t)
	osapi.Register(ts.Server, osapi.Config{Available: func() bool { return available }, Runner: fake.runner})
	target, err := client.Resolve(context.Background(), "unix://"+ts.Socket)
	if err != nil {
		t.Fatal(err)
	}
	c := client.New(target)
	t.Cleanup(c.Close)
	return c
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

// startOp calls a method that starts an op, and returns its op_id.
func startOp(t *testing.T, c *client.Client, method, params string) string {
	t.Helper()
	res, e := call(t, c, method, params)
	if e != nil {
		t.Fatalf("%s %s = %v", method, params, e)
	}
	var snap op.Snapshot
	if err := json.Unmarshal(res, &snap); err != nil || snap.OpID == "" || snap.State != op.Running || snap.Kind != method {
		t.Fatalf("%s returned %s, want a running op", method, res)
	}
	return snap.OpID
}

func wait(t *testing.T, c *client.Client, id string) op.Snapshot {
	t.Helper()
	res, e := call(t, c, "op.wait", `{"op_id":"`+id+`","timeout":"5s"}`)
	if e != nil {
		t.Fatal(e)
	}
	var w op.Waited
	if err := json.Unmarshal(res, &w); err != nil || !w.Done {
		t.Fatalf("op.wait = %s", res)
	}
	return w.Snapshot
}

const (
	downloadOnly = "sudo -n bootc upgrade --download-only"
	applyStaged  = "sudo -n bootc upgrade --from-downloaded"
)

func updatable() *fakeBootc {
	return &fakeBootc{
		status: hostJSON("stable", "v0.9.2", "", false, "v0.9.1"),
		steps: map[string]step{
			downloadOnly: {
				stdout: []string{"Pulling manifest...", "Fetched layers: 3/3"},
				stderr: []string{"note: download only"},
				then:   hostJSON("stable", "v0.9.2", "v0.9.3", true, "v0.9.1"),
			},
			applyStaged:                {then: hostJSON("stable", "v0.9.2", "v0.9.3", false, "v0.9.1")},
			applyStaged + " --apply":   {stdout: []string{"Rebooting..."}},
			"sudo -n systemctl reboot": {},
		},
	}
}

func TestCapabilityGating(t *testing.T) {
	for _, available := range []bool{false, true} {
		t.Run(fmt.Sprint(available), func(t *testing.T) {
			fake := updatable()
			var probes atomic.Int32
			ts := testserver.Start(t)
			osapi.Register(ts.Server, osapi.Config{
				Available: func() bool { probes.Add(1); return available },
				Runner:    fake.runner,
			})
			target, _ := client.Resolve(context.Background(), "unix://"+ts.Socket)
			c := client.New(target)
			defer c.Close()

			res, e := call(t, c, "server.status", "")
			if e != nil {
				t.Fatal(e)
			}
			var status struct{ Capabilities []string }
			json.Unmarshal(res, &status)
			if got := slices.Contains(status.Capabilities, "os"); got != available {
				t.Errorf("capabilities %v, want os listed: %v", status.Capabilities, available)
			}
			for _, m := range []struct{ method, params string }{
				{"os.status", ""}, {"os.update", ""}, {"os.switch", `{"channel":"dev"}`}, {"os.rollback", ""}, {"os.reboot", ""},
			} {
				_, e := call(t, c, m.method, m.params)
				if !available {
					if e == nil || e.Data.Code != rpc.CodeNotSupported {
						t.Errorf("%s without bootc = %v, want not_supported", m.method, e)
					}
					continue
				}
				if e != nil {
					t.Errorf("%s with bootc = %v", m.method, e)
				}
				if m.method != "os.status" {
					// Let the change finish before the next one starts.
					res, _ := call(t, c, "op.list", `{"state":"running"}`)
					var l op.List
					json.Unmarshal(res, &l)
					for _, s := range l.Ops {
						wait(t, c, s.OpID)
					}
				}
			}
			if !available && len(fake.Calls()) != 0 {
				t.Errorf("bootc ran without the capability: %v", fake.Calls())
			}
			if n := probes.Load(); n != 1 {
				t.Errorf("the probe ran %d times, want once", n)
			}
		})
	}
}

func TestStatus(t *testing.T) {
	fake := updatable()
	fake.status = hostJSON("stable", "v0.9.2", "v0.9.3", true, "v0.9.1")
	c := start(t, true, fake)
	res, e := call(t, c, "os.status", "{}")
	if e != nil {
		t.Fatal(e)
	}
	want := `{"channel":"stable","booted":"v0.9.2","downloaded":"v0.9.3","rollback":"v0.9.1","reboot_required":false}`
	if string(res) != want {
		t.Errorf("os.status = %s\nwant %s", res, want)
	}
}

func TestUpdateStreamsAndNeverRebootsByDefault(t *testing.T) {
	fake := updatable()
	c := start(t, true, fake)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, err := c.Subscribe(ctx, []string{"op.*"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	id := startOp(t, c, "os.update", `{}`)
	var logs []string
	var done op.Event
	for done.Kind != op.EventDone {
		ev, err := stream.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var data op.Event
		if err := json.Unmarshal(ev.Data, &data); err != nil || ev.Topic != op.Topic || data.OpID != id {
			t.Fatalf("event %s %s", ev.Topic, ev.Data)
		}
		switch data.Kind {
		case op.EventLog:
			logs = append(logs, string(data.Stream)+": "+data.Line)
		case op.EventDone:
			done = data
		}
	}
	wantLogs := []string{
		"stdout: Pulling manifest...",
		"stdout: Fetched layers: 3/3",
		"stderr: note: download only",
		"info: v0.9.3 starts at the next reboot.",
	}
	if strings.Join(logs, "\n") != strings.Join(wantLogs, "\n") {
		t.Errorf("logs:\n%s\nwant:\n%s", strings.Join(logs, "\n"), strings.Join(wantLogs, "\n"))
	}
	wantResult := `{"channel":"stable","booted":"v0.9.2","staged":"v0.9.3","rollback":"v0.9.1","reboot_required":true,"rebooting":false}`
	if done.State != op.Succeeded || string(done.Result) != wantResult {
		t.Errorf("done = %s %s %+v\nwant result %s", done.State, done.Result, done.Error, wantResult)
	}
	if got, want := fake.Calls(), []string{downloadOnly, applyStaged}; !slices.Equal(got, want) {
		t.Errorf("bootc ran %q, want %q: no --apply and no reboot", got, want)
	}
}

func TestUpdateRebootsWhenAsked(t *testing.T) {
	fake := updatable()
	c := start(t, true, fake)
	s := wait(t, c, startOp(t, c, "os.update", `{"reboot":true}`))
	if s.State != op.Succeeded {
		t.Fatalf("op = %+v", s)
	}
	var r osapi.Result
	json.Unmarshal(s.Result, &r)
	if !r.Rebooting || r.Staged != "v0.9.3" {
		t.Errorf("result %s, want rebooting into v0.9.3", s.Result)
	}
	if got, want := fake.Calls(), []string{downloadOnly, applyStaged + " --apply"}; !slices.Equal(got, want) {
		t.Errorf("bootc ran %q, want %q", got, want)
	}
}

func TestUpToDateNeverReboots(t *testing.T) {
	fake := updatable()
	fake.steps[downloadOnly] = step{}
	c := start(t, true, fake)
	s := wait(t, c, startOp(t, c, "os.update", `{"reboot":true}`))
	var r osapi.Result
	json.Unmarshal(s.Result, &r)
	if s.State != op.Succeeded || r.Rebooting || r.RebootRequired {
		t.Errorf("op = %s %s", s.State, s.Result)
	}
	if got, want := fake.Calls(), []string{downloadOnly}; !slices.Equal(got, want) {
		t.Errorf("bootc ran %q, want %q", got, want)
	}
}

func TestSwitchRollbackAndReboot(t *testing.T) {
	const image = "ghcr.io/jeremytondo/atelier-linux"
	for _, tt := range []struct {
		method, params string
		steps          map[string]step
		calls          []string
		rebooting      bool
	}{
		{
			method: "os.switch", params: `{"channel":"dev"}`,
			steps: map[string]step{
				"sudo -n bootc switch --download-only " + image + ":dev": {then: hostJSON("stable", "v0.9.2", "dev-3cf5189", true, "v0.9.1")},
				applyStaged: {},
			},
			calls: []string{"sudo -n bootc switch --download-only " + image + ":dev", applyStaged},
		},
		{
			method: "os.rollback", params: `{}`,
			steps: map[string]step{"sudo -n bootc rollback": {}},
			calls: []string{"sudo -n bootc rollback"},
		},
		{
			method: "os.rollback", params: `{"reboot":true}`,
			steps: map[string]step{"sudo -n bootc rollback --apply": {}},
			calls: []string{"sudo -n bootc rollback --apply"}, rebooting: true,
		},
		{
			method: "os.reboot", params: `{}`,
			steps: map[string]step{"sudo -n systemctl reboot": {}},
			calls: []string{"sudo -n systemctl reboot"}, rebooting: true,
		},
	} {
		t.Run(tt.method+tt.params, func(t *testing.T) {
			fake := &fakeBootc{status: hostJSON("stable", "v0.9.2", "", false, "v0.9.1"), steps: tt.steps}
			c := start(t, true, fake)
			s := wait(t, c, startOp(t, c, tt.method, tt.params))
			var r osapi.Result
			json.Unmarshal(s.Result, &r)
			if s.State != op.Succeeded || r.Rebooting != tt.rebooting {
				t.Errorf("op = %s %s %+v, want rebooting %v", s.State, s.Result, s.Error, tt.rebooting)
			}
			if got := fake.Calls(); !slices.Equal(got, tt.calls) {
				t.Errorf("bootc ran %q, want %q", got, tt.calls)
			}
		})
	}
}

func TestBadParams(t *testing.T) {
	fake := updatable()
	c := start(t, true, fake)
	for _, tt := range []struct{ method, params, field, message string }{
		{"os.update", `{"restart":true}`, "restart", "unknown field \"restart\"; see `atelier api describe os.update`"},
		{"os.update", `{"reboot":"yes"}`, "reboot", ""},
		{"os.rollback", `{"force":true}`, "force", ""},
		{"os.reboot", `{"reboot":true}`, "reboot", ""},
		{"os.status", `{"verbose":true}`, "verbose", ""},
		{"os.switch", `{}`, "channel", ""},
		{"os.switch", `{"channel":"stabel"}`, "channel", "unknown channel \"stabel\": use stable, dev or a release such as v0.2.1; see `atelier api describe os.switch`"},
		{"os.switch", `{"image":"quay.io/x:latest"}`, "image", ""},
	} {
		_, e := call(t, c, tt.method, tt.params)
		if e == nil || e.Data.Code != rpc.CodeBadRequest || e.Data.Field != tt.field || tt.message != "" && e.Message != tt.message {
			t.Errorf("%s %s = %+v, want bad_request on %q", tt.method, tt.params, e, tt.field)
		}
	}
	if calls := fake.Calls(); len(calls) != 0 {
		t.Errorf("bootc ran %q for bad params", calls)
	}
}

func TestFailedCommandFailsTheOp(t *testing.T) {
	fake := updatable()
	fake.steps[downloadOnly] = step{
		stderr: []string{"error: pulling image: connection refused"},
		err:    errors.New("sudo -n bootc upgrade --download-only: exit status 1: error: pulling image: connection refused"),
	}
	c := start(t, true, fake)
	s := wait(t, c, startOp(t, c, "os.update", `{}`))
	if s.State != op.Failed || s.Error == nil || !strings.Contains(s.Error.Message, "exit status 1: error: pulling image") {
		t.Errorf("op = %s %+v, want failed with bootc's error", s.State, s.Error)
	}
	if got, want := fake.Calls(), []string{downloadOnly}; !slices.Equal(got, want) {
		t.Errorf("bootc ran %q, want %q", got, want)
	}
	// A failed change frees the machine for the next.
	fake.steps[downloadOnly] = step{}
	if s := wait(t, c, startOp(t, c, "os.update", `{}`)); s.State != op.Succeeded {
		t.Errorf("the next update = %s %+v", s.State, s.Error)
	}
}

func TestSudoPasswordRefuses(t *testing.T) {
	fake := updatable()
	fake.statusErr = errors.New("sudo -n bootc status --json: sudo: a password is required")
	c := start(t, true, fake)
	for _, m := range []string{"os.status", "os.update", "os.reboot"} {
		_, e := call(t, c, m, "")
		if e == nil || e.Data.Code != rpc.CodeRefused || !strings.Contains(e.Message, "without a password") {
			t.Errorf("%s = %+v, want refused", m, e)
		}
	}
	res, _ := call(t, c, "op.list", "")
	if string(res) != `{"ops":[]}` {
		t.Errorf("op.list = %s, want no op started", res)
	}

	// sudo may allow bootc status, but not the change.
	fake = updatable()
	fake.steps["sudo -n systemctl reboot"] = step{err: errors.New("sudo -n systemctl reboot: exit status 1: sudo: a password is required")}
	c = start(t, true, fake)
	s := wait(t, c, startOp(t, c, "os.reboot", ""))
	if s.State != op.Failed || s.Error == nil || s.Error.Code != rpc.CodeRefused {
		t.Errorf("os.reboot op = %s %+v, want failed as refused", s.State, s.Error)
	}
}

func TestOneChangeAtATime(t *testing.T) {
	fake := updatable()
	release := make(chan struct{})
	s := fake.steps[downloadOnly]
	s.block = release
	fake.steps[downloadOnly] = s
	c := start(t, true, fake)
	id := startOp(t, c, "os.update", `{}`)
	// The op has started once bootc runs.
	for deadline := time.Now().Add(5 * time.Second); len(fake.Calls()) == 0; {
		if time.Now().After(deadline) {
			t.Fatal("bootc never ran")
		}
		time.Sleep(5 * time.Millisecond)
	}
	statuses := fake.Statuses()
	_, e := call(t, c, "os.rollback", `{}`)
	if e == nil || e.Data.Code != rpc.CodeUnavailable || !strings.Contains(e.Message, id) {
		t.Errorf("os.rollback during os.update = %+v, want unavailable naming %s", e, id)
	}
	if n := fake.Statuses(); n != statuses {
		t.Errorf("the refused os.rollback ran bootc status %d times", n-statuses)
	}
	close(release)
	if s := wait(t, c, id); s.State != op.Succeeded {
		t.Errorf("os.update = %s %+v", s.State, s.Error)
	}
}

func TestConcurrentChanges(t *testing.T) {
	fake := updatable()
	release := make(chan struct{})
	s := fake.steps[downloadOnly]
	s.block = release
	fake.steps[downloadOnly] = s
	c := start(t, true, fake)

	const n = 8
	var wg sync.WaitGroup
	ids := make([]string, n)
	errs := make([]*rpc.Error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			res, err := c.Call(ctx, "os.update", json.RawMessage(`{}`))
			if err != nil {
				errs[i] = rpc.AsError(err)
				return
			}
			var snap op.Snapshot
			json.Unmarshal(res, &snap)
			ids[i] = snap.OpID
		}()
	}
	wg.Wait()
	var id string
	for i := range n {
		if ids[i] != "" {
			if id != "" {
				t.Fatalf("two changes started: %s and %s", id, ids[i])
			}
			id = ids[i]
		}
	}
	if id == "" {
		t.Fatalf("no change started: %v", errs)
	}
	for i := range n {
		if ids[i] == "" && (errs[i].Data.Code != rpc.CodeUnavailable || !strings.Contains(errs[i].Message, id)) {
			t.Errorf("call %d = %+v, want unavailable naming %s", i, errs[i], id)
		}
	}
	// The started op's job reads the status once more, then blocks in its
	// download; the refused calls never read it.
	for deadline := time.Now().Add(5 * time.Second); len(fake.Calls()) == 0; {
		if time.Now().After(deadline) {
			t.Fatal("bootc never ran")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if n := fake.Statuses(); n != 2 {
		t.Errorf("bootc status ran %d times, want 2: the started call's and its job's", n)
	}
	close(release)
	if s := wait(t, c, id); s.State != op.Succeeded {
		t.Errorf("os.update = %s %+v", s.State, s.Error)
	}
}

func TestRebootResult(t *testing.T) {
	for _, tt := range []struct {
		name, method, params, status string
		steps                        map[string]step
		want                         string
	}{
		{
			// v0.9.1 is also the rollback, but a switch stages it anew.
			name: "switch to the rollback's release", method: "os.switch", params: `{"channel":"v0.9.1","reboot":true}`,
			status: hostJSON("stable", "v0.9.2", "", false, "v0.9.1"),
			steps: map[string]step{
				"sudo -n bootc switch --download-only ghcr.io/jeremytondo/atelier-linux:v0.9.1": {then: hostJSON("stable", "v0.9.2", "v0.9.1", true, "v0.9.1")},
				applyStaged + " --apply": {},
			},
			want: `{"channel":"stable","booted":"v0.9.2","staged":"v0.9.1","rollback":"v0.9.1","reboot_required":true,"rebooting":true}`,
		},
		{
			name: "rollback discards a download", method: "os.rollback", params: `{"reboot":true}`,
			status: hostJSON("stable", "v0.9.2", "v0.9.3", true, "v0.9.1"),
			steps:  map[string]step{"sudo -n bootc rollback --apply": {}},
			want:   `{"channel":"stable","booted":"v0.9.2","staged":"v0.9.1","staged_is_rollback":true,"rollback":"v0.9.1","reboot_required":true,"rebooting":true}`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeBootc{status: tt.status, steps: tt.steps}
			c := start(t, true, fake)
			s := wait(t, c, startOp(t, c, tt.method, tt.params))
			if s.State != op.Succeeded || string(s.Result) != tt.want {
				t.Errorf("op = %s %s %+v\nwant result %s", s.State, s.Result, s.Error, tt.want)
			}
		})
	}
}

func TestSudoDenialRefuses(t *testing.T) {
	for _, msg := range []string{
		"sudo: Sorry, user ws is not allowed to execute '/usr/bin/bootc status --json' as root on ws1.",
		"ws is not in the sudoers file.",
		"sudo: Sorry, user ws may not run sudo on ws1.",
	} {
		fake := updatable()
		fake.statusErr = errors.New("sudo -n bootc status --json: exit status 1: " + msg)
		c := start(t, true, fake)
		_, e := call(t, c, "os.status", "")
		if e == nil || e.Data.Code != rpc.CodeRefused || !strings.Contains(e.Message, "sudo without a password") {
			t.Errorf("os.status with %q = %+v, want refused with the sudoers hint", msg, e)
		}
	}
}
