package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/command"
	"github.com/jeremytondo/atelier/internal/op"
	"github.com/jeremytondo/atelier/internal/osapi"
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
// waits delay, then for release if set (whatever its ctx), and fails with
// err or leaves the machine in then.
type osStep struct {
	lines   []string
	delay   time.Duration
	release chan struct{}
	err     error
	then    string
}

// fakeOS is a scripted bootc behind the server's os.*. It never runs a
// program.
type fakeOS struct {
	mu        sync.Mutex
	status    string
	statusErr error
	steps     map[string]osStep
	calls     []string
	// holdStatus makes every bootc status an op runs wait for its ctx to
	// end, so the op can be canceled before it changes anything.
	holdStatus bool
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
			applyStaged:              {then: bootcJSON("stable", "v0.9.2", "v0.9.3", false, "v0.9.1")},
			applyStaged + " --apply": {lines: []string{"Rebooting..."}},
			"sudo -n bootc switch --download-only ghcr.io/jeremytondo/atelier-os:dev": {
				lines: []string{"Switching..."},
				then:  bootcJSON("dev", "v0.9.2", "v0.9.3-dev.1", true, "v0.9.1"),
			},
			"sudo -n bootc rollback":         {then: strings.Replace(bootcJSON("stable", "v0.9.2", "", false, "v0.9.1"), `"rollbackQueued":false`, `"rollbackQueued":true`, 1)},
			"sudo -n bootc rollback --apply": {},
			rebootNow:                        {},
		},
	}
}

func (f *fakeOS) runner(o *op.Op) command.Runner { return fakeOSRunner{f, o} }

func (f *fakeOS) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// changes are the commands the fake ran that change the machine.
func (f *fakeOS) changes() []string {
	var changes []string
	for _, c := range f.Calls() {
		if c != "sudo -n bootc status --json" {
			changes = append(changes, c)
		}
	}
	return changes
}

type fakeOSRunner struct {
	*fakeOS
	o *op.Op
}

func (r fakeOSRunner) Run(ctx context.Context, name string, args ...string) error {
	f := r.fakeOS
	line := strings.Join(append([]string{name}, args...), " ")
	f.mu.Lock()
	f.calls = append(f.calls, line)
	s, ok := f.steps[line]
	f.mu.Unlock()
	if !ok {
		return fmt.Errorf("%s: the fake bootc has no step for it", line)
	}
	for _, l := range s.lines {
		r.o.Log(op.Stdout, l)
	}
	time.Sleep(s.delay)
	if s.release != nil {
		<-s.release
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
	line := strings.Join(append([]string{name}, args...), " ")
	f.mu.Lock()
	f.calls = append(f.calls, line)
	hold := f.holdStatus && r.o != nil
	status, err := f.status, f.statusErr
	f.mu.Unlock()
	if line != "sudo -n bootc status --json" {
		return "", fmt.Errorf("%s: unexpected", line)
	}
	if hold {
		<-ctx.Done()
		return "", ctx.Err()
	}
	return status, err
}

// osServer runs a test server whose os.* runs on fake, and is live when
// available, and returns it and the -H that names it.
func osServer(t *testing.T, available bool, fake *fakeOS) (*testserver.Server, string) {
	t.Helper()
	ts := startServer(t)
	osapi.Register(ts.Server, osapi.Config{Available: func() bool { return available }, Runner: fake.runner})
	return ts, "unix://" + ts.Socket
}

// notAtelierOS makes this machine not run Atelier OS, so atelier os run
// here fails, rather than running sudo or bootc.
func notAtelierOS(t *testing.T) {
	saved := atelierLinux
	t.Cleanup(func() { atelierLinux = saved })
	atelierLinux = func() (string, bool) { return "", false }
}

const updatableTable = "Channel     stable\nBooted      v0.9.2\nDownloaded  v0.9.3\nRollback    v0.9.1\n"

func TestOSRemoteStatus(t *testing.T) {
	notAtelierOS(t)
	fake := updatableOS()
	fake.status = bootcJSON("stable", "v0.9.2", "v0.9.3", true, "v0.9.1")
	_, host := osServer(t, true, fake)
	const statusJSON = `{"channel":"stable","booted":"v0.9.2","downloaded":"v0.9.3","rollback":"v0.9.1","reboot_required":false}` + "\n"

	for name, tt := range map[string]struct {
		env  string
		args []string
		want string
	}{
		"os":                     {args: []string{"-H", host, "os"}, want: updatableTable},
		"-H after":               {args: []string{"os", "-H", host}, want: updatableTable},
		"os --json":              {args: []string{"-H", host, "os", "--json"}, want: statusJSON},
		"channel":                {args: []string{"-H", host, "os", "channel"}, want: "stable\n"},
		"channel --json":         {args: []string{"-H", host, "os", "channel", "--json"}, want: statusJSON},
		"$ATELIER_HOST":          {env: host, args: []string{"os", "--json"}, want: statusJSON},
		"$ATELIER_HOST, -H \"\"": {env: host, args: []string{"os", "channel", "-H", ""}, want: "stable\n"},
		"--timeout":              {args: []string{"-H", host, "--timeout", "5s", "os"}, want: updatableTable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(client.HostEnv, tt.env)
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

// TestOSLocal: -H local, or no -H with $ATELIER_HOST unset, empty or local,
// runs bootc on this machine, never through a server, even when
// $ATELIER_HOST names one.
func TestOSLocal(t *testing.T) {
	notAtelierOS(t)
	fake := updatableOS()
	_, host := osServer(t, true, fake)
	for name, tt := range map[string]struct {
		env  string
		args []string
	}{
		"-H local":                {env: host, args: []string{"-H", "local", "os"}},
		"--host=local after":      {env: host, args: []string{"os", "channel", "--host=local"}},
		"-H local update":         {env: host, args: []string{"-H", "local", "os", "update", "--reboot"}},
		"-H local reboot":         {env: host, args: []string{"-H", "local", "os", "reboot"}},
		"$ATELIER_HOST local":     {env: "local", args: []string{"os", "rollback"}},
		"$ATELIER_HOST empty":     {args: []string{"os", "channel", "dev"}},
		"-H local --json":         {env: host, args: []string{"-H", "local", "os", "--json"}},
		"-H local channel --json": {env: host, args: []string{"-H", "local", "os", "channel", "--json"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(client.HostEnv, tt.env)
			stdout, stderr, code := cli(t, "", tt.args...)
			want := "this machine doesn't run Atelier OS, so atelier os has nothing to manage"
			if code != 4 || stdout != "" || !strings.Contains(stderr, want) {
				t.Errorf("atelier %s: exit %d, stdout %q, stderr %q; want not_supported, from this machine", strings.Join(tt.args, " "), code, stdout, stderr)
			}
		})
	}
	if calls := fake.Calls(); len(calls) != 0 {
		t.Errorf("the server ran %q", calls)
	}

	// --json can't report a change made here, which isn't an op.
	for _, args := range [][]string{{"os", "update"}, {"os", "channel", "dev"}, {"os", "rollback", "--reboot"}, {"os", "reboot"}} {
		args = append(args, "--json")
		stdout, stderr, code := cli(t, "", args...)
		if code != 2 || stdout != "" || !strings.Contains(stderr, `"code":"bad_request"`) || !strings.Contains(stderr, "only a server runs") {
			t.Errorf("atelier %s here: exit %d, stdout %q, stderr %q; want bad_request", strings.Join(args, " "), code, stdout, stderr)
		}
	}
}

func TestOSRemoteUpdate(t *testing.T) {
	fake := updatableOS()
	_, host := osServer(t, true, fake)
	stdout, stderr, code := cli(t, "", "-H", host, "os", "update")
	if code != 0 || stderr != "" {
		t.Fatalf("os update: exit %d: %s", code, stderr)
	}
	for _, want := range []string{
		"Started os.update as op op_", " on " + host + ".\n",
		"Pulling manifest...\nFetched layers: 3/3\nv0.9.3 starts at the next reboot.\n",
		"\nChannel    stable\nBooted     v0.9.2\nNext boot  v0.9.3\nRollback   v0.9.1\n",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("os update doesn't say %q:\n%s", want, stdout)
		}
	}
	if got, want := fake.changes(), []string{downloadOnly, applyStaged}; !slices.Equal(got, want) {
		t.Errorf("os update ran %q, want %q: no reboot without --reboot", got, want)
	}

	// --json waits for the op and prints it, as op wait does.
	fake = updatableOS()
	_, host = osServer(t, true, fake)
	stdout, stderr, code = cli(t, "", "-H", host, "os", "update", "--json")
	if code != 0 || stderr != "" {
		t.Fatalf("os update --json: exit %d: %s", code, stderr)
	}
	var w op.Waited
	oneLine(t, stdout, &w)
	if !w.Done || w.Kind != "os.update" || w.State != op.Succeeded ||
		string(w.Result) != `{"channel":"stable","booted":"v0.9.2","staged":"v0.9.3","rollback":"v0.9.1","reboot_required":true,"rebooting":false}` {
		t.Errorf("os update --json = %s", stdout)
	}

	// --reboot reboots into it.
	fake = updatableOS()
	_, host = osServer(t, true, fake)
	stdout, stderr, code = cli(t, "", "-H", host, "os", "update", "--reboot", "--json")
	oneLine(t, stdout, &w)
	if code != 0 || stderr != "" || w.State != op.Succeeded || !strings.Contains(string(w.Result), `"rebooting":true`) {
		t.Errorf("os update --reboot --json: exit %d, stdout %s, stderr %q", code, stdout, stderr)
	}
	if got, want := fake.changes(), []string{downloadOnly, applyStaged + " --apply"}; !slices.Equal(got, want) {
		t.Errorf("os update --reboot ran %q, want %q", got, want)
	}

	// Up to date: nothing staged, and nothing more to show than the log.
	fake = updatableOS()
	fake.steps[downloadOnly] = osStep{}
	_, host = osServer(t, true, fake)
	stdout, _, code = cli(t, "", "-H", host, "os", "update")
	if code != 0 || !strings.Contains(stdout, "v0.9.2 is up to date.\n") || !strings.HasSuffix(stdout, "\nChannel   stable\nBooted    v0.9.2\nRollback  v0.9.1\n") {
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
			args:    []string{"os", "channel", "dev"},
			changes: []string{"sudo -n bootc switch --download-only ghcr.io/jeremytondo/atelier-os:dev", applyStaged},
			kind:    "os.switch",
		},
		"channel dev --reboot": {
			args:    []string{"os", "channel", "dev", "--reboot"},
			changes: []string{"sudo -n bootc switch --download-only ghcr.io/jeremytondo/atelier-os:dev", applyStaged + " --apply"},
			kind:    "os.switch",
			result:  `"rebooting":true`,
		},
		"rollback": {
			args:    []string{"os", "rollback"},
			changes: []string{"sudo -n bootc rollback"},
			kind:    "os.rollback",
			result:  `"staged":"v0.9.1","staged_is_rollback":true`,
		},
		"rollback --reboot": {
			args:    []string{"os", "rollback", "--reboot"},
			changes: []string{"sudo -n bootc rollback --apply"},
			kind:    "os.rollback",
			result:  `"rebooting":true`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			fake := updatableOS()
			_, host := osServer(t, true, fake)
			stdout, stderr, code := cli(t, "", append([]string{"-H", host, "--json"}, tt.args...)...)
			var w op.Waited
			oneLine(t, stdout, &w)
			if code != 0 || stderr != "" || !w.Done || w.Kind != tt.kind || w.State != op.Succeeded || !strings.Contains(string(w.Result), tt.result) {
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
	stdout, stderr, code := cli(t, "", "-H", host, "os", "rollback")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "v0.9.1 starts at the next reboot.\n") || !strings.HasSuffix(stdout, "\nChannel    stable\nBooted     v0.9.2\nNext boot  v0.9.1 (rollback)\nRollback   v0.9.1\n") {
		t.Errorf("os rollback: exit %d, stderr %q:\n%s", code, stderr, stdout)
	}

	// An unknown channel never reaches the server.
	stdout, stderr, code = cli(t, "", "-H", host, "os", "channel", "stabel")
	if code != 2 || stdout != "" || !strings.Contains(stderr, "bad_request: unknown channel") {
		t.Errorf("os channel stabel: exit %d, %q %q", code, stdout, stderr)
	}
	if got := fake.changes(); !slices.Equal(got, []string{"sudo -n bootc rollback"}) {
		t.Errorf("ran %q", got)
	}
}

func TestOSRemoteReboot(t *testing.T) {
	fake := updatableOS()
	fake.status = bootcJSON("stable", "v0.9.2", "v0.9.3", false, "v0.9.1")
	_, host := osServer(t, true, fake)
	stdout, stderr, code := cli(t, "", "-H", host, "os", "reboot")
	if code != 0 || stderr != "" || !strings.HasPrefix(stdout, "Rebooting "+host+" (op op_") || !strings.Contains(stdout, "atelier -H "+host+" os shows what it booted") {
		t.Errorf("os reboot: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	stdout, stderr, code = cli(t, "", "-H", host, "os", "reboot", "--json")
	var s op.Snapshot
	oneLine(t, stdout, &s)
	if code != 0 || stderr != "" || s.Kind != "os.reboot" || s.OpID == "" {
		t.Errorf("os reboot --json: exit %d, stdout %s, stderr %q", code, stdout, stderr)
	}
	testutil.WaitFor(t, 5*time.Second, func() bool { return len(fake.changes()) == 2 })
	if got := fake.changes(); !slices.Equal(got, []string{rebootNow, rebootNow}) {
		t.Errorf("os reboot ran %q", got)
	}
}

func TestOSRemoteOpFails(t *testing.T) {
	fake := updatableOS()
	fake.steps[downloadOnly] = osStep{lines: []string{"Pulling manifest..."}, err: errors.New("sudo bootc upgrade --download-only: exit status 1: error: no space left on device")}
	_, host := osServer(t, true, fake)
	stdout, stderr, code := cli(t, "", "-H", host, "os", "update", "--json")
	var w op.Waited
	oneLine(t, stdout, &w)
	if code != 8 || stderr != "" || w.State != op.Failed || w.Error == nil || !strings.Contains(w.Error.Message, "no space left") {
		t.Errorf("os update --json: exit %d, stdout %s, stderr %q; want 8", code, stdout, stderr)
	}
	stdout, stderr, code = cli(t, "", "-H", host, "os", "update")
	if code != 8 || !strings.Contains(stdout, "Pulling manifest...\n") || strings.Contains(stdout, "Channel") ||
		!strings.HasPrefix(stderr, "atelier: op op_") || !strings.Contains(stderr, " failed: internal: ") {
		t.Errorf("os update: exit %d, stdout %q, stderr %q; want 8", code, stdout, stderr)
	}
}

func TestOSRemoteOpCanceled(t *testing.T) {
	fake := updatableOS()
	fake.holdStatus = true
	ts, host := osServer(t, true, fake)
	for _, args := range [][]string{{"os", "update", "--json"}, {"os", "update"}} {
		var stdout, stderr lockedBuffer
		done := make(chan error, 1)
		go func() {
			done <- run(context.Background(), append([]string{"-H", host}, args...), strings.NewReader(""), &stdout, &stderr)
		}()
		var id string
		testutil.WaitFor(t, 5*time.Second, func() bool {
			running := ts.Ops().List(op.Running)
			if len(running) == 1 {
				id = running[0].OpID
			}
			return id != ""
		})
		if args[len(args)-1] != "--json" {
			// Cancel once it's following the log.
			testutil.WaitFor(t, 5*time.Second, func() bool { return strings.Contains(stdout.String(), "Started os.update") })
		}
		if _, stderr, code := cli(t, "", "-H", host, "op", "cancel", id); code != 0 {
			t.Fatalf("op cancel: exit %d: %s", code, stderr)
		}
		var exit exitError
		if err := <-done; !errors.As(err, &exit) || exit.code != 9 {
			t.Errorf("atelier %s = %v, stdout %q, stderr %q; want exit 9", strings.Join(args, " "), err, stdout.String(), stderr.String())
		}
		if args[len(args)-1] == "--json" {
			var w op.Waited
			oneLine(t, stdout.String(), &w)
			if w.State != op.Canceled || w.OpID != id {
				t.Errorf("os update --json = %s", stdout.String())
			}
		} else if stderr.String() != "atelier: op "+id+" was canceled\n" {
			t.Errorf("os update: stderr %q", stderr.String())
		}
	}
	if changes := fake.changes(); len(changes) != 0 {
		t.Errorf("a canceled update ran %q", changes)
	}
}

// TestOSRemoteRebootDisconnects: when --reboot takes the machine, and its
// server, down before the op ends, following the log says so cleanly, and
// --json fails with unavailable.
func TestOSRemoteRebootDisconnects(t *testing.T) {
	for _, asJSON := range []bool{false, true} {
		t.Run(fmt.Sprint("json=", asJSON), func(t *testing.T) {
			fake := updatableOS()
			release := make(chan struct{})
			t.Cleanup(func() { close(release) })
			fake.steps[applyStaged+" --apply"] = osStep{lines: []string{"Rebooting..."}, release: release}
			ts, host := osServer(t, true, fake)
			args := []string{"-H", host, "os", "update", "--reboot"}
			if asJSON {
				args = append(args, "--json")
			}
			var stdout, stderr lockedBuffer
			done := make(chan error, 1)
			go func() {
				done <- run(context.Background(), args, strings.NewReader(""), &stdout, &stderr)
			}()
			testutil.WaitFor(t, 5*time.Second, func() bool { return slices.Contains(fake.changes(), applyStaged+" --apply") })
			if !asJSON {
				// Shut down once it's following the log.
				testutil.WaitFor(t, 5*time.Second, func() bool { return strings.Contains(stdout.String(), "Rebooting...\n") })
			}
			ts.Stop(t)
			var err error
			select {
			case err = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("atelier os update --reboot hung when the server went away")
			}
			var exit exitError
			switch {
			case asJSON:
				if !errors.As(err, &exit) || exit.code != 7 || stdout.String() != "" || !strings.Contains(stderr.String(), "went away before op") {
					t.Errorf("= %v, stdout %q, stderr %q; want exit 7", err, stdout.String(), stderr.String())
				}
			case err != nil || !strings.Contains(stdout.String(), "Rebooting...\n"+host+" went away before op ") || stderr.String() != "":
				t.Errorf("= %v, stdout %q, stderr %q; want it to say the server went away", err, stdout.String(), stderr.String())
			}
		})
	}
}

// TestOSRemoteTimeout: --timeout bounds the calls, not how long the change
// takes.
func TestOSRemoteTimeout(t *testing.T) {
	for _, args := range [][]string{{"os", "update"}, {"os", "update", "--json"}} {
		fake := updatableOS()
		step := fake.steps[downloadOnly]
		step.delay = 600 * time.Millisecond
		fake.steps[downloadOnly] = step
		_, host := osServer(t, true, fake)
		start := time.Now()
		stdout, stderr, code := cli(t, "", append([]string{"-H", host, "--timeout", "200ms"}, args...)...)
		if code != 0 || stderr != "" || !strings.Contains(stdout, "v0.9.3") || time.Since(start) < 600*time.Millisecond {
			t.Errorf("atelier %s with --timeout 200ms: exit %d after %v, stdout %q, stderr %q", strings.Join(args, " "), code, time.Since(start), stdout, stderr)
		}
	}
}

func TestOSRemoteErrors(t *testing.T) {
	// Without Atelier OS, as on macOS, os.* isn't live.
	_, host := osServer(t, false, updatableOS())
	for _, args := range [][]string{{"os"}, {"os", "channel"}, {"os", "update"}, {"os", "channel", "dev", "--reboot"}, {"os", "rollback"}, {"os", "reboot"}} {
		stdout, stderr, code := cli(t, "", append([]string{"-H", host}, args...)...)
		if code != 4 || stdout != "" || !strings.HasPrefix(stderr, "atelier: not_supported: ") {
			t.Errorf("atelier %s without os.*: exit %d, stdout %q, stderr %q; want 4", strings.Join(args, " "), code, stdout, stderr)
		}
	}
	stdout, stderr, code := cli(t, "", "-H", host, "os", "update", "--json")
	if code != 4 || stdout != "" || !strings.Contains(stderr, `"code":"not_supported"`) {
		t.Errorf("os update --json without os.*: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}

	// Without sudoers for the server, sudo -n refuses.
	fake := updatableOS()
	fake.statusErr = errors.New("sudo: a password is required")
	_, host = osServer(t, true, fake)
	for _, args := range [][]string{{"os"}, {"os", "update", "--reboot"}, {"os", "reboot", "--json"}} {
		stdout, stderr, code := cli(t, "", append([]string{"-H", host}, args...)...)
		if code != 5 || stdout != "" || !strings.Contains(stderr, "refused") || !strings.Contains(stderr, "sudoers") {
			t.Errorf("atelier %s without sudoers: exit %d, stdout %q, stderr %q; want 5", strings.Join(args, " "), code, stdout, stderr)
		}
	}
	if changes := fake.changes(); len(changes) != 0 {
		t.Errorf("ran %q", changes)
	}

	// Nothing answers.
	stdout, stderr, code = cli(t, "", "-H", "unix://"+t.TempDir()+"/server.sock", "os")
	if code != 7 || stdout != "" || !strings.Contains(stderr, "unavailable") {
		t.Errorf("os with no server: exit %d, stdout %q, stderr %q; want 7", code, stdout, stderr)
	}
}
