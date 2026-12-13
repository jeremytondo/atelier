package osapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/command"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/osapi"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testclient"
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
		return fmt.Sprintf(`{"image":{"image":{"image":"ghcr.io/jeremytondo/atelier-os:%s"},"version":%q,"imageDigest":"sha256:0123456789abcdef"},"downloadOnly":%v}`, channel, version, downloadOnly)
	}
	return fmt.Sprintf(`{"spec":{"image":{"image":"ghcr.io/jeremytondo/atelier-os:%s"}},"status":{"booted":%s,"staged":%s,"rollback":%s,"rollbackQueued":false}}`,
		channel, entry(booted, false), entry(staged, downloaded), entry(rollback, false))
}

// step is what the fake bootc does for one command line.
type step struct {
	stdout, stderr []string
	err            error
	// then is the status JSON afterwards, if it changes.
	then string
	// block, when set, holds the command until it's closed, or ctx is
	// done unless stubborn, as a program the server can't signal is.
	block    chan struct{}
	stubborn bool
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
func (f *fakeBootc) runner(o *job.Job) command.Runner { return fakeRunner{f, o} }

// fakeRunner runs the fake's commands in o.
type fakeRunner struct {
	*fakeBootc
	o *job.Job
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
			if !s.stubborn {
				return ctx.Err()
			}
			<-s.block
		}
	}
	for _, out := range []struct {
		stream job.Stream
		lines  []string
	}{{job.Stdout, s.stdout}, {job.Stderr, s.stderr}} {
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

// start runs a test server with os.* on the fake, live when available says
// so, and returns a client for it.
func start(t *testing.T, available func() bool, fake *fakeBootc) (*client.Client, *testserver.Server) {
	t.Helper()
	ts := testserver.Start(t)
	osapi.Register(ts.Server, osapi.Config{RebootWindow: time.Millisecond, BootID: func() string { return "before" }, Available: available, Runner: fake.runner})
	return testclient.New(t, ts), ts
}

func yes() bool { return true }

// running waits until the fake has run a command.
func running(t *testing.T, fake *fakeBootc) {
	t.Helper()
	testutil.WaitFor(t, 5*time.Second, func() bool { return len(fake.Calls()) > 0 })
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
			c, _ := start(t, func() bool { probes.Add(1); return available }, fake)

			res, e := testclient.Call(t, c, "server.status", "")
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
				_, e := testclient.Call(t, c, m.method, m.params)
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
					res, _ := testclient.Call(t, c, "job.list", `{"state":"running"}`)
					var l job.List
					json.Unmarshal(res, &l)
					for _, s := range l.Jobs {
						testclient.Wait(t, c, s.JobID)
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
	c, _ := start(t, yes, fake)
	res, e := testclient.Call(t, c, "os.status", "{}")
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
	c, _ := start(t, yes, fake)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, err := c.Subscribe(ctx, []string{"job.*"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	id := testclient.StartJob(t, c, "os.update", `{}`)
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
			logs = append(logs, string(data.Stream)+": "+data.Line)
		case job.EventDone:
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
	if done.State != job.Succeeded || string(done.Result) != wantResult {
		t.Errorf("done = %s %s %+v\nwant result %s", done.State, done.Result, done.Error, wantResult)
	}
	if got, want := fake.Calls(), []string{downloadOnly, applyStaged}; !slices.Equal(got, want) {
		t.Errorf("bootc ran %q, want %q: no --apply and no reboot", got, want)
	}
}

func TestUpdateRebootsWhenAsked(t *testing.T) {
	fake := updatable()
	c, _ := start(t, yes, fake)
	s := testclient.Wait(t, c, testclient.StartJob(t, c, "os.update", `{"reboot":true}`))
	if s.State != job.Unknown || s.Verification == nil {
		t.Fatalf("job = %+v", s)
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
	c, _ := start(t, yes, fake)
	s := testclient.Wait(t, c, testclient.StartJob(t, c, "os.update", `{"reboot":true}`))
	var r osapi.Result
	json.Unmarshal(s.Result, &r)
	if s.State != job.Succeeded || r.Rebooting || r.RebootRequired {
		t.Errorf("job = %s %s", s.State, s.Result)
	}
	if got, want := fake.Calls(), []string{downloadOnly}; !slices.Equal(got, want) {
		t.Errorf("bootc ran %q, want %q", got, want)
	}
}

func TestSwitchRollbackAndReboot(t *testing.T) {
	const image = "ghcr.io/jeremytondo/atelier-os"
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
			c, _ := start(t, yes, fake)
			s := testclient.Wait(t, c, testclient.StartJob(t, c, tt.method, tt.params))
			var r osapi.Result
			json.Unmarshal(s.Result, &r)
			want := job.Succeeded
			if tt.rebooting {
				want = job.Unknown
			}
			if s.State != want || r.Rebooting != tt.rebooting {
				t.Errorf("job = %s %s %+v, want rebooting %v", s.State, s.Result, s.Error, tt.rebooting)
			}
			if got := fake.Calls(); !slices.Equal(got, tt.calls) {
				t.Errorf("bootc ran %q, want %q", got, tt.calls)
			}
		})
	}
}

func TestBadParams(t *testing.T) {
	fake := updatable()
	c, _ := start(t, yes, fake)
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
		_, e := testclient.Call(t, c, tt.method, tt.params)
		if e == nil || e.Data.Code != rpc.CodeBadRequest || e.Data.Field != tt.field || tt.message != "" && e.Message != tt.message {
			t.Errorf("%s %s = %+v, want bad_request on %q", tt.method, tt.params, e, tt.field)
		}
	}
	if calls := fake.Calls(); len(calls) != 0 {
		t.Errorf("bootc ran %q for bad params", calls)
	}
}

func TestFailedCommandFailsTheJob(t *testing.T) {
	fake := updatable()
	fake.steps[downloadOnly] = step{
		stderr: []string{"error: pulling image: connection refused"},
		err:    errors.New("sudo -n bootc upgrade --download-only: exit status 1: error: pulling image: connection refused"),
	}
	c, _ := start(t, yes, fake)
	s := testclient.Wait(t, c, testclient.StartJob(t, c, "os.update", `{}`))
	if s.State != job.Failed || s.Error == nil || !strings.Contains(s.Error.Message, "exit status 1: error: pulling image") {
		t.Errorf("job = %s %+v, want failed with bootc's error", s.State, s.Error)
	}
	if got, want := fake.Calls(), []string{downloadOnly}; !slices.Equal(got, want) {
		t.Errorf("bootc ran %q, want %q", got, want)
	}
	// A failed change frees the machine for the next.
	fake.steps[downloadOnly] = step{}
	if s := testclient.Wait(t, c, testclient.StartJob(t, c, "os.update", `{}`)); s.State != job.Succeeded {
		t.Errorf("the next update = %s %+v", s.State, s.Error)
	}
}

func TestSudoPasswordRefuses(t *testing.T) {
	fake := updatable()
	fake.statusErr = errors.New("sudo -n bootc status --json: sudo: a password is required")
	c, _ := start(t, yes, fake)
	for _, m := range []string{"os.status", "os.update", "os.reboot"} {
		_, e := testclient.Call(t, c, m, "")
		if e == nil || e.Data.Code != rpc.CodeRefused || !strings.Contains(e.Message, "without a password") {
			t.Errorf("%s = %+v, want refused", m, e)
		}
	}
	res, _ := testclient.Call(t, c, "job.list", "")
	if string(res) != `{"jobs":[]}` {
		t.Errorf("job.list = %s, want no job started", res)
	}

	// sudo may allow bootc status, but not the change.
	fake = updatable()
	fake.steps["sudo -n systemctl reboot"] = step{err: errors.New("sudo -n systemctl reboot: exit status 1: sudo: a password is required")}
	c, _ = start(t, yes, fake)
	s := testclient.Wait(t, c, testclient.StartJob(t, c, "os.reboot", ""))
	if s.State != job.Failed || s.Error == nil || s.Error.Code != rpc.CodeRefused {
		t.Errorf("os.reboot job = %s %+v, want failed as refused", s.State, s.Error)
	}
}

func TestOneChangeAtATime(t *testing.T) {
	fake := updatable()
	release := make(chan struct{})
	s := fake.steps[downloadOnly]
	s.block = release
	fake.steps[downloadOnly] = s
	c, _ := start(t, yes, fake)
	id := testclient.StartJob(t, c, "os.update", `{}`)
	// The job has started once bootc runs.
	running(t, fake)
	statuses := fake.Statuses()
	_, e := testclient.Call(t, c, "os.rollback", `{}`)
	if e == nil || e.Data.Code != rpc.CodeUnavailable || !strings.Contains(e.Message, id) {
		t.Errorf("os.rollback during os.update = %+v, want unavailable naming %s", e, id)
	}
	if n := fake.Statuses(); n != statuses {
		t.Errorf("the refused os.rollback ran bootc status %d times", n-statuses)
	}
	close(release)
	if s := testclient.Wait(t, c, id); s.State != job.Succeeded {
		t.Errorf("os.update = %s %+v", s.State, s.Error)
	}
}

func TestConcurrentChanges(t *testing.T) {
	fake := updatable()
	release := make(chan struct{})
	s := fake.steps[downloadOnly]
	s.block = release
	fake.steps[downloadOnly] = s
	c, _ := start(t, yes, fake)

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
			var snap job.Snapshot
			json.Unmarshal(res, &snap)
			ids[i] = snap.JobID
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
	// The started job's job reads the status once more, then blocks in its
	// download; the refused calls never read it.
	running(t, fake)
	if n := fake.Statuses(); n != 2 {
		t.Errorf("bootc status ran %d times, want 2: the started call's and its job's", n)
	}
	close(release)
	if s := testclient.Wait(t, c, id); s.State != job.Succeeded {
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
				"sudo -n bootc switch --download-only ghcr.io/jeremytondo/atelier-os:v0.9.1": {then: hostJSON("stable", "v0.9.2", "v0.9.1", true, "v0.9.1")},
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
			c, _ := start(t, yes, fake)
			s := testclient.Wait(t, c, testclient.StartJob(t, c, tt.method, tt.params))
			if s.State != job.Unknown || string(s.Result) != tt.want {
				t.Errorf("job = %s %s %+v\nwant result %s", s.State, s.Result, s.Error, tt.want)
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
		c, _ := start(t, yes, fake)
		_, e := testclient.Call(t, c, "os.status", "")
		if e == nil || e.Data.Code != rpc.CodeRefused || !strings.Contains(e.Message, "sudo without a password") {
			t.Errorf("os.status with %q = %+v, want refused with the sudoers hint", msg, e)
		}
	}
}

// TestUncancelable checks a change can't be canceled once bootc runs, and
// that a late bootc readback can describe effects but cannot change the
// verdict after the server handed history to its replacement.
func TestUncancelable(t *testing.T) {
	fake := updatable()
	release := make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	s := fake.steps[downloadOnly]
	s.block, s.stubborn = release, true
	fake.steps[downloadOnly] = s
	c, ts := start(t, yes, fake)
	id := testclient.StartJob(t, c, "os.update", `{}`)
	running(t, fake)
	if _, e := testclient.Call(t, c, "job.cancel", `{"job_id":"`+id+`"}`); e == nil || e.Data.Code != rpc.CodeRefused {
		t.Errorf("job.cancel once bootc runs = %+v, want refused", e)
	}

	// Shutdown doesn't wait for bootc, which carries on.
	shut := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		shut <- ts.Shutdown(ctx)
	}()
	select {
	case err := <-shut:
		if err != nil {
			t.Errorf("Shutdown = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown waited for bootc")
	}
	next := testserver.StartWith(t, testserver.Options{Dir: ts.Dir})
	replacement := testclient.New(t, next)
	before := testclient.Wait(t, replacement, id)
	if before.State != job.Unknown || before.Error == nil || before.EndedAt == nil {
		t.Fatalf("replacement before late completion = %+v, want unknown", before)
	}
	finish()
	testutil.WaitFor(t, 5*time.Second, func() bool {
		s, _ := ts.Jobs().Get(id, false)
		return s.Done()
	})
	snap, _ := ts.Jobs().Get(id, false)
	if snap.State != job.Unknown || snap.Error == nil || *snap.Error != *before.Error || !strings.Contains(string(snap.Result), `"staged":"v0.9.3"`) {
		t.Errorf("late completion = %s %s %+v, want unknown with the observed staged version", snap.State, snap.Result, snap.Error)
	}
	next.Stop(t)
	again := testserver.StartWith(t, testserver.Options{Dir: ts.Dir})
	after := testclient.Wait(t, testclient.New(t, again), id)
	if after.State != job.Unknown || after.Error == nil || *after.Error != *before.Error || after.EndedAt == nil || !after.EndedAt.Equal(*before.EndedAt) {
		t.Errorf("late worker altered recovered history: before %+v after %+v", before, after)
	}
}

// TestSudoRules checks the sudoers rules os.* documents allow exactly the
// commands it runs, and that docs/setup.md lists them.
func TestSudoRules(t *testing.T) {
	type rule struct {
		path string
		args string
		re   *regexp.Regexp
	}
	var rules []rule
	for _, r := range osapi.SudoRules {
		path, args, _ := strings.Cut(r, " ")
		ru := rule{path: path, args: args}
		if strings.HasPrefix(args, "^") && strings.HasSuffix(args, "$") {
			ru.re = regexp.MustCompile(args)
		}
		rules = append(rules, ru)
	}
	allowed := func(line string) bool {
		args, ok := strings.CutPrefix(line, "sudo -n ")
		if !ok {
			return false
		}
		name, rest, _ := strings.Cut(args, " ")
		for _, r := range rules {
			if r.path == "/usr/bin/"+name && (r.re != nil && r.re.MatchString(rest) || r.re == nil && r.args == rest) {
				return true
			}
		}
		return false
	}

	// Every command a change runs, and the status read, is allowed.
	const image = "ghcr.io/jeremytondo/atelier-os"
	var ran []string
	run := func(method, params string, fake *fakeBootc) {
		c, _ := start(t, yes, fake)
		testclient.Wait(t, c, testclient.StartJob(t, c, method, params))
		ran = append(ran, fake.Calls()...)
	}
	run("os.update", `{}`, updatable())
	run("os.update", `{"reboot":true}`, updatable())
	run("os.reboot", `{}`, updatable())
	for _, reboot := range []string{"false", "true"} {
		run("os.rollback", `{"reboot":`+reboot+`}`, &fakeBootc{status: hostJSON("stable", "v0.9.2", "", false, "v0.9.1"), steps: map[string]step{
			"sudo -n bootc rollback": {}, "sudo -n bootc rollback --apply": {},
		}})
	}
	for _, channel := range []string{"stable", "dev", "v0.9.1", "v10.20.30"} {
		run("os.switch", `{"channel":"`+channel+`"}`, &fakeBootc{status: hostJSON("other", "v0.9.2", "", false, "v0.9.1"), steps: map[string]step{
			"sudo -n bootc switch --download-only " + image + ":" + channel: {then: hostJSON("other", "v0.9.2", "v0.9.3", true, "v0.9.1")},
			applyStaged: {},
		}})
	}
	ran = append(ran, "sudo -n bootc status --json")
	for _, line := range ran {
		if !allowed(line) {
			t.Errorf("os.* runs %q, which the sudoers rules don't allow", line)
		}
	}
	for _, line := range []string{
		"sudo -n bootc switch --download-only quay.io/evil:latest",
		"sudo -n bootc switch --download-only " + image + ":v1.2.3 --apply",
		"sudo -n bootc switch " + image + ":dev",
		"sudo -n bootc upgrade",
		"sudo -n bootc usr-overlay",
		"sudo -n systemctl poweroff",
	} {
		if allowed(line) {
			t.Errorf("the sudoers rules allow %q", line)
		}
	}

	docs, err := os.ReadFile("../../docs/setup.md")
	if err != nil {
		t.Fatal(err)
	}
	if want := "NOPASSWD: " + strings.Join(osapi.SudoRules, ", "); !strings.Contains(string(docs), want) {
		t.Errorf("docs/setup.md doesn't list the sudoers rules:\n%s", want)
	}
}

// The old server goes away while the reboot command is blocked. The next
// server sees only a private history file and independently read machine state.
func TestVerifyReboot(t *testing.T) {
	const short = "sha256:0123456789abcdef"
	image := "sha256:" + strings.Repeat("a", 64)
	other := "sha256:" + strings.Repeat("b", 64)
	status := func(channel, digest string) string {
		return strings.ReplaceAll(hostJSON(channel, "same-label", "", false, ""), short, digest)
	}
	for _, tc := range []struct {
		name, method, boot, observed string
		state                        job.State
	}{
		{"plain reboot", "os.reboot", "new", "", job.Succeeded},
		{"same boot", "os.reboot", "old", "", job.Unknown},
		{"missing boot", "os.reboot", "", "", job.Unknown},
		{"update", "os.update", "new", status("stable", image), job.Succeeded},
		{"same label wrong digest", "os.update", "new", status("stable", other), job.Failed},
		{"unavailable status", "os.update", "new", "", job.Unknown},
		{"missing full digest", "os.update", "new", status("stable", short), job.Unknown},
		{"same image new channel", "os.switch", "new", status("dev", image), job.Succeeded},
		{"same image wrong channel", "os.switch", "new", status("stable", image), job.Failed},
		{"staged channel differs from booted", "os.switch", "new", strings.Replace(status("stable", image), ":stable", ":dev", 1), job.Failed},
		{"rollback", "os.rollback", "new", status("stable", image), job.Succeeded},
		{"previously staged", "os.reboot", "new", status("stable", other), job.Failed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := updatable()
			fake.status = strings.ReplaceAll(hostJSON("stable", "same-label", "", false, "previous"), short, image)
			reboot := "sudo -n systemctl reboot"
			params := "{}"
			switch tc.method {
			case "os.update":
				fake.status = strings.ReplaceAll(hostJSON("stable", "same-label", "same-label", true, ""), short, image)
				params = `{"reboot":true}`
				reboot = applyStaged + " --apply"
			case "os.switch":
				params = `{"channel":"dev","reboot":true}`
				fake.steps["sudo -n bootc switch --download-only ghcr.io/jeremytondo/atelier-os:dev"] = step{then: strings.ReplaceAll(hostJSON("stable", "same-label", "same-label", true, ""), short, image)}
				reboot = applyStaged + " --apply"
			case "os.rollback":
				params = `{"reboot":true}`
				reboot = "sudo -n bootc rollback --apply"
			}
			if tc.name == "previously staged" {
				fake.status = strings.ReplaceAll(hostJSON("stable", "same-label", "same-label", false, ""), short, image)
			}
			fake.steps[reboot] = step{block: make(chan struct{})}
			launch := func(dir, id string, machine *fakeBootc) *testserver.Server {
				return testserver.StartWith(t, testserver.Options{Dir: dir, Configure: func(srv *server.Server) {
					osapi.Register(srv, osapi.Config{Available: yes, Runner: machine.runner, BootID: func() string { return id }})
				}})
			}
			first := launch("", "old", fake)
			id := testclient.StartJob(t, testclient.New(t, first), tc.method, params)
			testutil.WaitFor(t, 5*time.Second, func() bool { return slices.Contains(fake.Calls(), reboot) })
			first.Stop(t)
			after := &fakeBootc{status: tc.observed}
			next := launch(first.Dir, tc.boot, after)
			got := testclient.Wait(t, testclient.New(t, next), id)
			v := got.Verification
			if got.JobID != id || got.State != tc.state || v == nil || v.PreviousBoot != "old" || v.Boot != tc.boot || !got.LogsUnavailable || got.EndedAt == nil || tc.state != job.Succeeded && got.Error == nil {
				t.Fatalf("recovered %+v evidence %+v", got, v)
			}
			if v.Deployment && (v.ExpectedDigest != image || tc.observed != "" && v.ObservedDigest == "" && tc.name != "missing full digest") {
				t.Fatalf("missing deployment evidence %+v", v)
			}
			count := 0
			for _, call := range fake.Calls() {
				if call == reboot {
					count++
				}
			}
			if count != 1 || len(after.Calls()) != 0 {
				t.Fatalf("dispatches %v after restart %v", fake.Calls(), after.Calls())
			}
			next.Stop(t)
			// Later boots cannot overwrite an already resolved job.
			last := launch(first.Dir, "later", &fakeBootc{status: status("stable", other)})
			again := testclient.Wait(t, testclient.New(t, last), id)
			if again.State != got.State || *again.Verification != *v {
				t.Fatalf("changed after another restart: %+v", again)
			}
		})
	}
}

func TestVerificationWriteAfterDownload(t *testing.T) {
	f := updatable()
	release := make(chan struct{})
	step := f.steps[downloadOnly]
	step.block = release
	f.steps[downloadOnly] = step
	c, ts := start(t, yes, f)
	id := testclient.StartJob(t, c, "os.update", `{"reboot":true}`)
	running(t, f)
	path := filepath.Join(ts.Dir, "jobs.json")
	if err := os.Rename(path, path+".backup"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	close(release)
	s := testclient.Wait(t, c, id)
	var r osapi.Result
	if s.State != job.Failed || s.Error == nil || !strings.Contains(s.Error.Message, "withheld") || strings.Contains(s.Error.Message, "No change started") || json.Unmarshal(s.Result, &r) != nil || r.Downloaded != "v0.9.3" || r.Rebooting || !slices.Equal(f.Calls(), []string{downloadOnly}) {
		t.Fatalf("calls %v state %s result %s error %+v", f.Calls(), s.State, s.Result, s.Error)
	}
}
