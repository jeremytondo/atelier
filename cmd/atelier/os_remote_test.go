package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/command"
	"github.com/jeremytondo/atelier/internal/fleet"
	"github.com/jeremytondo/atelier/internal/integrations/bootc"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/osapi"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
)

// bootcJSON is `bootc status --json` for a machine following channel that
// booted booted, with staged waiting (download-only if downloaded) and
// rollback behind it.
func bootcJSON(channel, booted, staged string, downloaded bool, rollback string) string {
	entry := func(version string, downloadOnly bool) string {
		if version == "" {
			return "null"
		}
		return fmt.Sprintf(`{"image":{"image":{"image":"ghcr.io/jeremytondo/atelier-os:%s"},"version":%q,"imageDigest":"sha256:0123"},"downloadOnly":%v}`, channel, version, downloadOnly)
	}
	return fmt.Sprintf(`{"spec":{"image":{"image":"ghcr.io/jeremytondo/atelier-os:%s"}},"status":{"booted":%s,"staged":%s,"rollback":%s,"rollbackQueued":false}}`,
		channel, entry(booted, false), entry(staged, downloaded), entry(rollback, false))
}

// osStep is what the fake bootc does for one command line: it logs lines,
// waits delay, then for release if set (whatever its ctx), or for its ctx to
// end if untilCanceled, returning ctx's error, and fails with err or leaves
// the machine in then.
type osStep struct {
	lines         []string
	delay         time.Duration
	release       chan struct{}
	untilCanceled bool
	err           error
	then          string
}

// fakeOS is a scripted bootc, behind the server's os.* or atelier os run
// here. It never runs a program. Its steps are keyed by the commands the
// server runs, with sudo -n. Interactive direct recovery omits -n.
type fakeOS struct {
	mu        sync.Mutex
	status    string
	statusErr error
	steps     map[string]osStep
	calls     []string
	// holdStatus makes every bootc status a job runs wait for its ctx to
	// end, so the job can be canceled before it changes anything; then it
	// fails, or with answerCanceled, answers anyway.
	holdStatus     bool
	answerCanceled bool
}

const (
	downloadOnly = "sudo -n bootc upgrade --download-only"
	applyStaged  = "sudo -n bootc upgrade --from-downloaded"
	rebootNow    = "sudo -n systemctl reboot"
)

// updatableOS is a stable machine on v0.9.2 with v0.9.3 to download.
func updatableOS() *fakeOS {
	return &fakeOS{
		status: bootcJSON("stable", "v0.9.2", "", false, "v0.9.1"),
		steps: map[string]osStep{
			downloadOnly: {
				lines: []string{"Pulling manifest...", "Fetched layers: 3/3"},
				then:  bootcJSON("stable", "v0.9.2", "v0.9.3", true, "v0.9.1"),
			},
			applyStaged: {then: bootcJSON("stable", "v0.9.2", "v0.9.3", false, "v0.9.1")},
			// As real bootc does, --apply starts the reboot, then blocks
			// until it's killed.
			applyStaged + " --apply": {lines: []string{"Rebooting..."}, untilCanceled: true},
			"sudo -n bootc switch --download-only ghcr.io/jeremytondo/atelier-os:dev": {
				lines: []string{"Switching..."},
				then:  bootcJSON("dev", "v0.9.2", "v0.9.3-dev.1", true, "v0.9.1"),
			},
			"sudo -n bootc rollback":         {then: strings.Replace(bootcJSON("stable", "v0.9.2", "", false, "v0.9.1"), `"rollbackQueued":false`, `"rollbackQueued":true`, 1)},
			"sudo -n bootc rollback --apply": {untilCanceled: true},
			rebootNow:                        {},
		},
	}
}

func (f *fakeOS) runner(o *job.Job) command.Runner { return fakeOSRunner{f, o} }

func (f *fakeOS) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// changes are the commands the fake ran that change the machine.
func (f *fakeOS) changes() []string {
	var changes []string
	for _, c := range f.Calls() {
		if !strings.HasSuffix(c, " bootc status --json") {
			changes = append(changes, c)
		}
	}
	return changes
}

type fakeOSRunner struct {
	*fakeOS
	o *job.Job
}

// call records a command line, and returns it as the server would run it.
func (f *fakeOS) call(name string, args ...string) (line, key string) {
	line = strings.Join(append([]string{name}, args...), " ")
	f.mu.Lock()
	f.calls = append(f.calls, line)
	f.mu.Unlock()
	key = line
	if !strings.HasPrefix(key, "sudo -n ") {
		key = strings.Replace(key, "sudo ", "sudo -n ", 1)
	}
	return line, key
}

func (r fakeOSRunner) Run(ctx context.Context, name string, args ...string) error {
	// As exec does, never start a program once ctx has ended.
	if err := ctx.Err(); err != nil {
		return err
	}
	f := r.fakeOS
	line, key := f.call(name, args...)
	f.mu.Lock()
	s, ok := f.steps[key]
	f.mu.Unlock()
	if !ok {
		return fmt.Errorf("%s: the fake bootc has no step for it", line)
	}
	if r.o != nil {
		for _, l := range s.lines {
			r.o.Log(job.Stdout, l)
		}
	}
	time.Sleep(s.delay)
	if s.release != nil {
		<-s.release
	}
	if s.untilCanceled {
		<-ctx.Done()
		return ctx.Err()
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

func (r fakeOSRunner) Output(ctx context.Context, name string, args ...string) (string, error) {
	f := r.fakeOS
	line, key := f.call(name, args...)
	f.mu.Lock()
	hold := f.holdStatus && r.o != nil
	status, err, answer := f.status, f.statusErr, f.answerCanceled
	f.mu.Unlock()
	if key != "sudo -n bootc status --json" {
		return "", fmt.Errorf("%s: unexpected", line)
	}
	if hold {
		<-ctx.Done()
		if !answer {
			return "", ctx.Err()
		}
	}
	return status, err
}

// osServer runs a test server whose os.* runs on fake, and is live when
// available, and returns it and the -S that names it. This machine then
// doesn't run Atelier OS, so a command that ran here by mistake would fail
// rather than change it.
func osServer(t *testing.T, available bool, fake *fakeOS) (*testserver.Server, string) {
	t.Helper()
	notAtelierOS(t)
	t.Setenv("HOME", t.TempDir())
	ts := startServer(t)
	osapi.Register(ts.Server, osapi.Config{RebootWindow: time.Millisecond, BootID: func() string { return "before" }, Available: func() bool { return available }, Runner: fake.runner})
	return ts, "unix://" + ts.Socket
}

// refuseBootc is localBootc's runner in tests unless a test replaces it:
// running sudo or bootc on the machine running the tests is a bug.
type refuseBootc struct{}

func (refuseBootc) Run(_ context.Context, name string, args ...string) error {
	panic(fmt.Sprintf("a test ran %s %s on this machine", name, strings.Join(args, " ")))
}

func (refuseBootc) Output(_ context.Context, name string, args ...string) (string, error) {
	panic(fmt.Sprintf("a test ran %s %s on this machine", name, strings.Join(args, " ")))
}

// localOS makes atelier os run here act on fake, as on an Atelier OS
// machine.
func localOS(t *testing.T, fake *fakeOS) {
	t.Helper()
	savedLinux, savedBootc := atelierLinux, localBootc
	t.Cleanup(func() { atelierLinux, localBootc = savedLinux, savedBootc })
	atelierLinux = func() (string, bool) { return "v0.9.2", true }
	localBootc = func(command.Streams) bootc.Bootc { return bootc.Bootc{Runner: fakeOSRunner{fake, nil}} }
}

// notAtelierOS makes this machine not run Atelier OS, so atelier os run
// here fails, rather than running sudo or bootc.
func notAtelierOS(t *testing.T) {
	saved := atelierLinux
	t.Cleanup(func() { atelierLinux = saved })
	atelierLinux = func() (string, bool) { return "", false }
}

const updatableTable = "Channel          stable\nBooted           v0.9.2\nDownloaded       v0.9.3\nRollback         v0.9.1\nReboot required  false\n"

func TestOSRemoteStatus(t *testing.T) {
	fake := updatableOS()
	fake.status = bootcJSON("stable", "v0.9.2", "v0.9.3", true, "v0.9.1")
	_, host := osServer(t, true, fake)
	const statusJSON = `{"channel":"stable","booted":"v0.9.2","downloaded":"v0.9.3","rollback":"v0.9.1","reboot_required":false}` + "\n"

	for name, tt := range map[string]struct {
		env  string
		args []string
		want string
	}{
		"status":            {args: []string{"--endpoint", host, "os", "status"}, want: updatableTable},
		"-S after":          {args: []string{"os", "status", "--endpoint", host}, want: updatableTable},
		"status --json":     {args: []string{"--endpoint", host, "os", "status", "--json"}, want: statusJSON},
		"--request-timeout": {args: []string{"--endpoint", host, "--request-timeout", "5s", "os", "status"}, want: updatableTable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(client.ServerEnv, tt.env)
			stdout, stderr, code := cli(t, "", tt.args...)
			if code != 0 || stdout != tt.want || stderr != "" {
				t.Errorf("atelier %s: exit %d, stdout %q, stderr %q; want %q", strings.Join(tt.args, " "), code, stdout, stderr, tt.want)
			}
		})
	}
	if changes := fake.changes(); len(changes) != 0 {
		t.Errorf("reading the status ran %q", changes)
	}
}

func TestOSRemoteUpdate(t *testing.T) {
	fake := updatableOS()
	_, host := osServer(t, true, fake)
	stdout, stderr, code := cli(t, "", "--endpoint", host, "os", "update")
	if code != 0 || stderr != "" {
		t.Fatalf("os update: exit %d: %s", code, stderr)
	}
	for _, want := range []string{
		"Started os.update as job job_", " on " + host + ".\n",
		"Pulling manifest...\nFetched layers: 3/3\nv0.9.3 starts at the next reboot.\n",
		"\nChannel          stable\nBooted           v0.9.2\nStaged           v0.9.3\nRollback         v0.9.1\nReboot required  true\n",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("os update doesn't say %q:\n%s", want, stdout)
		}
	}
	if got, want := fake.changes(), []string{downloadOnly, applyStaged}; !slices.Equal(got, want) {
		t.Errorf("os update ran %q, want %q: no reboot without --reboot", got, want)
	}

	// --json waits for the job and prints it, as job wait does.
	fake = updatableOS()
	_, host = osServer(t, true, fake)
	stdout, stderr, code = cli(t, "", "--endpoint", host, "os", "update", "--json")
	if code != 0 || stderr != "" {
		t.Fatalf("os update --json: exit %d: %s", code, stderr)
	}
	var w job.Waited
	oneLine(t, stdout, &w)
	if !w.Done || w.Kind != "os.update" || w.State != job.Succeeded ||
		string(w.Result) != `{"channel":"stable","booted":"v0.9.2","staged":"v0.9.3","rollback":"v0.9.1","reboot_required":true,"rebooting":false}` {
		t.Errorf("os update --json = %s", stdout)
	}

	// Up to date: nothing staged, and nothing more to show than the log.
	fake = updatableOS()
	fake.steps[downloadOnly] = osStep{}
	_, host = osServer(t, true, fake)
	stdout, _, code = cli(t, "", "--endpoint", host, "os", "update")
	if code != 0 || !strings.Contains(stdout, "v0.9.2 is up to date.\n") || !strings.HasSuffix(stdout, "\nChannel          stable\nBooted           v0.9.2\nRollback         v0.9.1\nReboot required  false\n") {
		t.Errorf("os update when up to date: exit %d:\n%s", code, stdout)
	}
}

func TestOSRemoteChannelAndRollback(t *testing.T) {
	for name, tt := range map[string]struct {
		args    []string
		changes []string
		kind    string
		result  string
	}{
		"channel dev": {
			args:    []string{"os", "switch", "dev"},
			changes: []string{"sudo -n bootc switch --download-only ghcr.io/jeremytondo/atelier-os:dev", applyStaged},
			kind:    "os.switch",
		},
		"rollback": {
			args:    []string{"os", "rollback"},
			changes: []string{"sudo -n bootc rollback"},
			kind:    "os.rollback",
			result:  `"staged":"v0.9.1","staged_is_rollback":true`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			fake := updatableOS()
			_, host := osServer(t, true, fake)
			stdout, stderr, code := cli(t, "", append([]string{"--endpoint", host, "--json"}, tt.args...)...)
			var w job.Waited
			oneLine(t, stdout, &w)
			if code != 0 || stderr != "" || !w.Done || w.Kind != tt.kind || w.State != job.Succeeded || !strings.Contains(string(w.Result), tt.result) {
				t.Errorf("exit %d, stdout %s, stderr %q", code, stdout, stderr)
			}
			if got := fake.changes(); !slices.Equal(got, tt.changes) {
				t.Errorf("ran %q, want %q", got, tt.changes)
			}
		})
	}

	// Without --json, it follows the log, then shows the status.
	fake := updatableOS()
	_, host := osServer(t, true, fake)
	stdout, stderr, code := cli(t, "", "--endpoint", host, "os", "rollback")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "v0.9.1 starts at the next reboot.\n") || !strings.HasSuffix(stdout, "\nChannel          stable\nBooted           v0.9.2\nStaged           v0.9.1 (rollback)\nRollback         v0.9.1\nReboot required  true\n") {
		t.Errorf("os rollback: exit %d, stderr %q:\n%s", code, stderr, stdout)
	}

	// An unknown channel never reaches the server.
	stdout, stderr, code = cli(t, "", "--endpoint", host, "os", "switch", "stabel")
	if code != 2 || stdout != "" || !strings.Contains(stderr, "bad_request: unknown channel") {
		t.Errorf("os switch stabel: exit %d, %q %q", code, stdout, stderr)
	}
	if got := fake.changes(); !slices.Equal(got, []string{"sudo -n bootc rollback"}) {
		t.Errorf("ran %q", got)
	}
}

func TestOSRemoteReboot(t *testing.T) {
	fake := updatableOS()
	fake.status = bootcJSON("stable", "v0.9.2", "v0.9.3", false, "v0.9.1")
	_, host := osServer(t, true, fake)
	stdout, stderr, code := cli(t, "", "--endpoint", host, "os", "reboot")
	if code != 11 || !strings.Contains(stderr, "unknown") || !strings.Contains(stdout, "previous_boot_id") {
		t.Errorf("os reboot: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	stdout, stderr, code = cli(t, "", "--endpoint", host, "os", "reboot", "--json")
	var w job.Waited
	oneLine(t, stdout, &w)
	if code != 11 || stderr != "" || w.Kind != "os.reboot" || w.JobID == "" || w.State != job.Unknown || !w.Done {
		t.Errorf("os reboot --json: exit %d, stdout %s, stderr %q", code, stdout, stderr)
	}
	// --request-timeout past job.wait's longest doesn't make the wait a bad request.
	stdout, stderr, code = cli(t, "", "--endpoint", host, "--request-timeout", "25h", "os", "reboot", "--json")
	if code != 11 || stderr != "" || !strings.Contains(stdout, `"kind":"os.reboot"`) {
		t.Errorf("os reboot --request-timeout 25h: exit %d, stdout %s, stderr %q", code, stdout, stderr)
	}
	if got := fake.changes(); !slices.Equal(got, []string{rebootNow, rebootNow, rebootNow}) {
		t.Errorf("os reboot ran %q", got)
	}

	// A reboot that fails, such as without sudoers for systemctl, isn't
	// reported as rebooting.
	fake = updatableOS()
	fake.steps[rebootNow] = osStep{err: errors.New("sudo -n systemctl reboot: sudo: a password is required")}
	_, host = osServer(t, true, fake)
	stdout, stderr, code = cli(t, "", "--endpoint", host, "os", "reboot")
	if code != 8 || stdout != "" || !strings.HasPrefix(stderr, "atelier: job job_") || !strings.Contains(stderr, " failed: refused: ") {
		t.Errorf("os reboot failing: exit %d, stdout %q, stderr %q; want 8", code, stdout, stderr)
	}
	stdout, stderr, code = cli(t, "", "--endpoint", host, "os", "reboot", "--json")
	oneLine(t, stdout, &w)
	if code != 8 || stderr != "" || w.State != job.Failed || w.Error == nil || w.Error.Code != "refused" {
		t.Errorf("os reboot --json failing: exit %d, stdout %s, stderr %q; want 8", code, stdout, stderr)
	}
}

func TestOSRebootStillRunning(t *testing.T) {
	saved := rebootWait
	t.Cleanup(func() { rebootWait = saved })
	rebootWait = 250 * time.Millisecond
	fake := updatableOS()
	release := make(chan struct{})
	fake.steps[rebootNow] = osStep{release: release}
	ts, host := osServer(t, true, fake)
	defer close(release)
	out, stderr, code := cli(t, "", "--endpoint", host, "os", "reboot", "--json")
	var w job.Waited
	oneLine(t, out, &w)
	if code != 10 || stderr != "" || w.Done || w.State != job.Running || w.Kind != "os.reboot" || w.JobID == "" {
		t.Fatalf("unfinished reboot: exit %d, stdout %s, stderr %s", code, out, stderr)
	}
	if _, err := ts.Jobs().Get(w.JobID, false); err != nil || !slices.Equal(fake.changes(), []string{rebootNow}) {
		t.Fatalf("job %s: %v, ran %q", w.JobID, err, fake.Calls())
	}
}

// A disconnection during job.wait cannot confirm the reboot.
func TestOSRemoteRebootGoesDown(t *testing.T) {
	shortReconnect(t, 300*time.Millisecond, 300*time.Millisecond)
	fake := updatableOS()
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	fake.steps[rebootNow] = osStep{release: release}
	ts, _ := osServer(t, true, fake)
	// A graceful shutdown can still return a valid error. Cut the
	// connection while job.wait is pending instead.
	waiting := make(chan struct{})
	proxy := newOSProxy(t, ts, func(_ http.ResponseWriter, r *http.Request) {
		close(waiting)
		<-r.Context().Done()
	})
	host := proxy.host
	var stdout, stderr lockedBuffer
	done := make(chan error, 1)
	go func() {
		done <- run(context.Background(), []string{"--endpoint", host, "os", "reboot"}, strings.NewReader(""), &stdout, &stderr)
	}()
	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("os reboot never waited for its job")
	}
	proxy.close()
	ts.Stop(t)
	select {
	case err := <-done:
		var exit exitError
		if !errors.As(err, &exit) || exit.code != 7 || stdout.String() != "" || !strings.Contains(stderr.String(), "atelier --endpoint "+host+" os status") {
			t.Errorf("os reboot as the server goes down = %v, stdout %q, stderr %q", err, stdout.String(), stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("os reboot hung as the server went down")
	}

	// With --request-timeout 0, a server that stops answering still can't keep it
	// waiting.
	saved := rebootWait
	t.Cleanup(func() { rebootWait = saved })
	rebootWait = 300 * time.Millisecond
	checkRebootWait(t, "", 6, "outcome is unknown")
}

func TestOSRemoteRebootWaitReply(t *testing.T) {
	shortReconnect(t, 300*time.Millisecond, 300*time.Millisecond)
	t.Run("wrong operation", func(t *testing.T) {
		checkRebootWait(t, `{"jsonrpc":"2.0","id":1,"result":{"job_id":"job_other","kind":"os.reboot","state":"succeeded","done":true}}`, 7, "different job")
	})
	t.Run("incomplete outcome", func(t *testing.T) {
		checkRebootWait(t, `{"jsonrpc":"2.0","id":1,"result":{"state":"succeeded","done":false}}`, 7, "inconsistent outcome")
	})
	t.Run("mismatched ID", func(t *testing.T) {
		checkRebootWait(t, `{"jsonrpc":"2.0","id":99,"result":{"state":"succeeded"}}`, 7, "invalid or mismatched")
	})
	t.Run("malformed", func(t *testing.T) {
		checkRebootWait(t, `{"jsonrpc":"2.0","id":1}`, 7, "invalid or mismatched")
	})
	t.Run("unavailable", func(t *testing.T) {
		checkRebootWait(t, `{"jsonrpc":"2.0","id":1,"error":{"code":-32003,"message":"the server is shutting down","data":{"code":"unavailable"}}}`, 7, "the server is shutting down")
	})
	t.Run("timeout", func(t *testing.T) {
		checkRebootWait(t, `{"jsonrpc":"2.0","id":1,"error":{"code":-32002,"message":"job timed out","data":{"code":"timeout"}}}`, 6, "job timed out")
	})
}

// Let os.reboot through once, then substitute reply for job.wait or stall it.
func checkRebootWait(t *testing.T, reply string, wantExit int, wantMessage string) {
	t.Helper()
	fake := updatableOS()
	ts, _ := osServer(t, true, fake)
	proxy := newOSProxy(t, ts, func(w http.ResponseWriter, r *http.Request) {
		if reply == "" {
			<-r.Context().Done()
			return
		}
		io.WriteString(w, reply)
	})
	out, errOut, code := cli(t, "", "--endpoint", proxy.host, "--request-timeout", "0", "os", "reboot", "--json")
	testutil.WaitFor(t, 5*time.Second, func() bool { return len(fake.changes()) > 0 })
	if got := fake.changes(); !slices.Equal(got, []string{rebootNow}) {
		t.Errorf("os reboot ran %q", got)
	}
	var report jsonError
	oneLine(t, errOut, &report)
	if code != wantExit || out != "" || !strings.Contains(report.Error.Message, wantMessage) || !strings.Contains(report.Error.Message, "job wait job_") {
		t.Errorf("os reboot: exit %d, stdout %q, stderr %q; want exit %d and %q", code, out, errOut, wantExit, wantMessage)
	}
}

func TestOSRemoteJobFails(t *testing.T) {
	fake := updatableOS()
	fake.steps[downloadOnly] = osStep{lines: []string{"Pulling manifest..."}, err: errors.New("sudo bootc upgrade --download-only: exit status 1: error: no space left on device")}
	_, host := osServer(t, true, fake)
	stdout, stderr, code := cli(t, "", "--endpoint", host, "os", "update", "--json")
	var w job.Waited
	oneLine(t, stdout, &w)
	if code != 8 || stderr != "" || w.State != job.Failed || w.Error == nil || !strings.Contains(w.Error.Message, "no space left") {
		t.Errorf("os update --json: exit %d, stdout %s, stderr %q; want 8", code, stdout, stderr)
	}
	stdout, stderr, code = cli(t, "", "--endpoint", host, "os", "update")
	if code != 8 || !strings.Contains(stdout, "Pulling manifest...\n") || strings.Contains(stdout, "Channel") ||
		!strings.HasPrefix(stderr, "atelier: job job_") || !strings.Contains(stderr, " failed: internal: ") {
		t.Errorf("os update: exit %d, stdout %q, stderr %q; want 8", code, stdout, stderr)
	}
}

func TestOSRemoteJobCanceled(t *testing.T) {
	fake := updatableOS()
	fake.holdStatus = true
	ts, host := osServer(t, true, fake)
	for _, args := range [][]string{{"os", "update", "--json"}, {"os", "update"}} {
		var stdout, stderr lockedBuffer
		done := make(chan error, 1)
		go func() {
			done <- run(context.Background(), append([]string{"--endpoint", host}, args...), strings.NewReader(""), &stdout, &stderr)
		}()
		var id string
		testutil.WaitFor(t, 5*time.Second, func() bool {
			running := ts.Jobs().List(job.Running)
			if len(running) == 1 {
				id = running[0].JobID
			}
			return id != ""
		})
		if args[len(args)-1] != "--json" {
			// Cancel once it's following the log.
			testutil.WaitFor(t, 5*time.Second, func() bool { return strings.Contains(stdout.String(), "Started os.update") })
		}
		if _, stderr, code := cli(t, "", "--endpoint", host, "job", "cancel", id); code != 0 {
			t.Fatalf("job cancel: exit %d: %s", code, stderr)
		}
		var exit exitError
		if err := <-done; !errors.As(err, &exit) || exit.code != 9 {
			t.Errorf("atelier %s = %v, stdout %q, stderr %q; want exit 9", strings.Join(args, " "), err, stdout.String(), stderr.String())
		}
		if args[len(args)-1] == "--json" {
			var w job.Waited
			oneLine(t, stdout.String(), &w)
			if w.State != job.Canceled || w.JobID != id {
				t.Errorf("os update --json = %s", stdout.String())
			}
		} else if stderr.String() != "atelier: job "+id+" was canceled\n" {
			t.Errorf("os update: stderr %q", stderr.String())
		}
	}
	if changes := fake.changes(); len(changes) != 0 {
		t.Errorf("a canceled update ran %q", changes)
	}
}

// osProxy substitutes a job.wait handler after dispatch through a private socket.
type osProxy struct {
	host  string
	close func()
}

func newOSProxy(t *testing.T, ts *testserver.Server, wait http.HandlerFunc) *osProxy {
	t.Helper()
	return recoveryProxy(t, ts, func(w http.ResponseWriter, r *http.Request, method string, next http.Handler) {
		if method == "job.wait" && wait != nil {
			wait(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func recoveryProxy(t *testing.T, ts *testserver.Server, intercept func(http.ResponseWriter, *http.Request, string, http.Handler)) *osProxy {
	t.Helper()
	p := &osProxy{}
	socket := filepath.Join(testutil.SocketDir(t), "proxy.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	rp := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(&url.URL{Scheme: "http", Host: "atelier"}) },
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "unix", ts.Socket)
		}},
		ErrorLog: log.New(io.Discard, "", 0),
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call struct{ Method string }
		if r.URL.Path == "/rpc" {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			json.Unmarshal(body, &call)
		}
		intercept(w, r, call.Method, rp)
	})}
	go srv.Serve(ln)
	p.close = func() { srv.Close() }
	t.Cleanup(p.close)
	p.host = "unix://" + socket
	return p
}

// TestOSRemoteCanceledBeforeReboot: a job canceled before it reboots, as a
// rollback can be, which runs nothing before its reboot, never says it's
// rebooting, and doesn't reboot.
func TestOSRemoteCanceledBeforeReboot(t *testing.T) {
	fake := updatableOS()
	fake.holdStatus, fake.answerCanceled = true, true
	ts, host := osServer(t, true, fake)
	var stdout, stderr lockedBuffer
	done := make(chan error, 1)
	go func() {
		done <- run(context.Background(), []string{"--endpoint", host, "os", "rollback", "--reboot=true", "--json"}, strings.NewReader(""), &stdout, &stderr)
	}()
	var id string
	testutil.WaitFor(t, 5*time.Second, func() bool {
		if running := ts.Jobs().List(job.Running); len(running) == 1 {
			id = running[0].JobID
		}
		return id != ""
	})
	if _, errOut, code := cli(t, "", "--endpoint", host, "job", "cancel", id); code != 0 {
		t.Fatalf("job cancel: exit %d: %s", code, errOut)
	}
	var err error
	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("os rollback --reboot hung")
	}
	var exit exitError
	var w job.Waited
	oneLine(t, stdout.String(), &w)
	if !errors.As(err, &exit) || exit.code != 9 || w.State != job.Canceled || w.JobID != id {
		t.Errorf("os rollback --reboot --json = %v, stdout %q, stderr %q; want exit 9", err, stdout.String(), stderr.String())
	}
	if changes := fake.changes(); len(changes) != 0 {
		t.Errorf("a canceled rollback ran %q", changes)
	}
	s, _ := ts.Jobs().Get(id, true)
	for _, l := range s.Logs {
		if strings.HasPrefix(l.Line, osapi.RebootLogPrefix) {
			t.Errorf("a canceled rollback logged %q", l.Line)
		}
	}
}

// TestOSRemoteRebootFails: a reboot that fails while the server stays up is
// a failure, though the log said it was rebooting.
func TestOSRemoteRebootFails(t *testing.T) {
	for _, asJSON := range []bool{false, true} {
		fake := updatableOS()
		fake.steps[applyStaged+" --apply"] = osStep{err: errors.New("sudo -n bootc upgrade --from-downloaded --apply: exit status 1: error: failed to reboot")}
		_, host := osServer(t, true, fake)
		args := []string{"--endpoint", host, "os", "update", "--reboot=true"}
		if asJSON {
			args = append(args, "--json")
		}
		stdout, stderr, code := cli(t, "", args...)
		if asJSON {
			var w job.Waited
			oneLine(t, stdout, &w)
			if code != 8 || stderr != "" || w.State != job.Failed || !w.Done || w.Error == nil || !strings.Contains(w.Error.Message, "failed to reboot") {
				t.Errorf("os update --reboot --json: exit %d, stdout %s, stderr %q; want 8", code, stdout, stderr)
			}
			continue
		}
		if code != 8 || !strings.Contains(stdout, "Requesting reboot into v0.9.3.\n") || strings.Contains(stdout, "went away") || !strings.Contains(stderr, " failed: internal: ") {
			t.Errorf("os update --reboot: exit %d, stdout %q, stderr %q; want 8", code, stdout, stderr)
		}
	}
}

// TestOSRemoteLostBeforeReboot: losing the server before the job reaches its
// reboot isn't a reboot: the job may still be running.
func TestOSRemoteLostBeforeReboot(t *testing.T) {
	shortReconnect(t, 300*time.Millisecond, 300*time.Millisecond)
	for _, asJSON := range []bool{false, true} {
		for _, reboot := range []bool{false, true} {
			t.Run(fmt.Sprintf("json=%v/reboot=%v", asJSON, reboot), func(t *testing.T) {
				fake := updatableOS()
				release := make(chan struct{})
				t.Cleanup(func() { close(release) })
				step := fake.steps[downloadOnly]
				step.release = release
				fake.steps[downloadOnly] = step
				ts, host := osServer(t, true, fake)
				args := []string{"--endpoint", host, "os", "update"}
				if reboot {
					args = append(args, "--reboot=true")
				}
				if asJSON {
					args = append(args, "--json")
				}
				var stdout, stderr lockedBuffer
				done := make(chan error, 1)
				go func() {
					done <- run(context.Background(), args, strings.NewReader(""), &stdout, &stderr)
				}()
				testutil.WaitFor(t, 5*time.Second, func() bool { return slices.Contains(fake.changes(), downloadOnly) })
				if !asJSON {
					testutil.WaitFor(t, 5*time.Second, func() bool { return strings.Contains(stdout.String(), "Pulling manifest...\n") })
				}
				ts.Stop(t)
				var err error
				select {
				case err = <-done:
				case <-time.After(10 * time.Second):
					t.Fatal("atelier os update hung when the server went away")
				}
				var exit exitError
				msg := stderr.String()
				if asJSON {
					var e struct {
						Error struct {
							Message string
						}
					}
					oneLine(t, msg, &e)
					msg = "atelier: unavailable: " + e.Error.Message
				}
				if !errors.As(err, &exit) || exit.code != 7 || strings.Contains(stdout.String(), "{") ||
					!strings.HasPrefix(msg, "atelier: unavailable: lost job job_") || !strings.Contains(msg, " on "+host+" (") ||
					!strings.Contains(msg, "outcome is unknown") || !strings.Contains(msg, "atelier --endpoint "+host+" job wait job_") || !strings.Contains(msg, "atelier --endpoint "+host+" os status") {
					t.Errorf("= %v, stdout %q, stderr %q; want exit 7, naming the job", err, stdout.String(), stderr.String())
				}
			})
		}
	}
}

// TestOSRemoteTimeout: --request-timeout bounds the calls, not how long the change
// takes.
func TestOSRemoteTimeout(t *testing.T) {
	for _, args := range [][]string{{"os", "update"}, {"os", "update", "--json"}} {
		fake := updatableOS()
		step := fake.steps[downloadOnly]
		step.delay = 600 * time.Millisecond
		fake.steps[downloadOnly] = step
		_, host := osServer(t, true, fake)
		start := time.Now()
		stdout, stderr, code := cli(t, "", append([]string{"--endpoint", host, "--request-timeout", "200ms"}, args...)...)
		if code != 0 || stderr != "" || !strings.Contains(stdout, "v0.9.3") || time.Since(start) < 600*time.Millisecond {
			t.Errorf("atelier %s with --request-timeout 200ms: exit %d after %v, stdout %q, stderr %q", strings.Join(args, " "), code, time.Since(start), stdout, stderr)
		}
	}
}

func TestOSRemoteErrors(t *testing.T) {
	// Without Atelier OS, as on macOS, os.* isn't live.
	_, host := osServer(t, false, updatableOS())
	for _, args := range [][]string{{"os", "status"}, {"os", "update"}, {"os", "switch", "dev", "--reboot=true"}, {"os", "rollback"}, {"os", "reboot"}} {
		stdout, stderr, code := cli(t, "", append([]string{"--endpoint", host}, args...)...)
		if code != 4 || stdout != "" || !strings.HasPrefix(stderr, "atelier: not_supported: ") {
			t.Errorf("atelier %s without os.*: exit %d, stdout %q, stderr %q; want 4", strings.Join(args, " "), code, stdout, stderr)
		}
	}
	stdout, stderr, code := cli(t, "", "--endpoint", host, "os", "update", "--json")
	if code != 4 || stdout != "" || !strings.Contains(stderr, `"code":"not_supported"`) {
		t.Errorf("os update --json without os.*: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}

	// Without sudoers for the server, sudo -n refuses.
	fake := updatableOS()
	fake.statusErr = errors.New("sudo: a password is required")
	_, host = osServer(t, true, fake)
	for _, args := range [][]string{{"os", "status"}, {"os", "update", "--reboot=true"}, {"os", "reboot", "--json"}} {
		stdout, stderr, code := cli(t, "", append([]string{"--endpoint", host}, args...)...)
		if code != 5 || stdout != "" || !strings.Contains(stderr, "refused") || !strings.Contains(stderr, "sudoers") {
			t.Errorf("atelier %s without sudoers: exit %d, stdout %q, stderr %q; want 5", strings.Join(args, " "), code, stdout, stderr)
		}
	}
	if changes := fake.changes(); len(changes) != 0 {
		t.Errorf("ran %q", changes)
	}

	// Nothing answers.
	stdout, stderr, code = cli(t, "", "--endpoint", "unix://"+t.TempDir()+"/server.sock", "os", "status")
	if code != 7 || stdout != "" || !strings.Contains(stderr, "unavailable") {
		t.Errorf("os with no server: exit %d, stdout %q, stderr %q; want 7", code, stdout, stderr)
	}
}

func TestRebootHintUsesOriginalRoute(t *testing.T) {
	ts := testserver.Start(t)
	t.Setenv("ATELIER_SOCKET", ts.Socket)
	old := directHost
	defer func() { directHost = old }()
	directHost = func(context.Context, string) (fleet.ListEntry, error) {
		return fleet.ListEntry{Host: "mini", NodeID: "nMini", Endpoint: "unix://" + ts.Socket, Status: fleet.Online}, nil
	}
	job.RegisterStart[osapi.Result](ts.Registry(), rpc.Spec{Name: "os.reboot", Safety: rpc.Mutating, Summary: "fixture"}, func(context.Context, struct{}) (job.Snapshot, error) {
		return ts.Jobs().Start("os.reboot", func(context.Context, *job.Job) (any, error) { return osapi.Result{Rebooting: true}, nil })
	})
	for _, route := range []string{"--host @self", "--host mini", "--endpoint unix://" + ts.Socket} {
		out, detail, code := cli(t, "", append(strings.Fields(route), "os", "reboot")...)
		if code != 0 || !strings.Contains(out, "atelier "+route+" os status") {
			t.Errorf("%s: %d %s %s", route, code, out, detail)
		}
	}
}
