package serviceapi_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/service"
	"github.com/jeremytondo/atelier/internal/serviceapi"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testclient"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
)

// writeFile writes content at path, making its directory, executable when
// exec is set.
func writeFile(t *testing.T, path, content string, exec bool) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	mode := os.FileMode(0o644)
	if exec {
		mode = 0o755
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	return path
}

// miseInstall makes a mise install of tool at version in home, with its
// latest link, as mise lays them out.
func miseInstall(t *testing.T, home, dir, version string) {
	t.Helper()
	installs := filepath.Join(home, ".local", "share", "mise", "installs", dir)
	if err := os.MkdirAll(filepath.Join(installs, version), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("./"+version, filepath.Join(installs, "latest")); err != nil {
		t.Fatal(err)
	}
}

// fakeT3 is a fake T3 Code in home: its launcher in ~/.local/bin, whose
// service status prints what status says, and builds in T3's
// runtime/versions. Every t3 that runs `service install` logs who it is in
// ran and leaves the service installed at 0.1.15.
type fakeT3 struct {
	home, status, ran string
}

func newFakeT3(t *testing.T, home, status string) *fakeT3 {
	t.Helper()
	f := &fakeT3{home: home, status: filepath.Join(home, "t3-status"), ran: filepath.Join(home, "t3-ran")}
	f.setStatus(t, status)
	f.binary(t, filepath.Join(home, ".local", "bin", "t3"), "launcher")
	return f
}

func (f *fakeT3) setStatus(t *testing.T, status string) {
	t.Helper()
	writeFile(t, f.status, status, false)
}

// binary writes a t3 at path that logs itself as who.
func (f *fakeT3) binary(t *testing.T, path, who string) string {
	t.Helper()
	return writeFile(t, path, `#!/bin/sh
case "$1 $2" in
"service status") cat '`+f.status+`' ;;
"service install")
	echo "`+who+` $*" >> '`+f.ran+`'
	printf 'Status: installed · t3@0.1.15\n' > '`+f.status+`'
	echo "Installed T3's service." ;;
*) echo "unexpected $*" >&2; exit 2 ;;
esac
`, true)
}

// runs is what ran service install, in order.
func (f *fakeT3) runs(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(f.ran)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

const (
	installedT3   = "Status: installed · t3@0.1.14-nightly.20261203.5664\n"
	needsRepairT3 = "Status: needs an update or repair\n"
)

// fakeMise is a mise in home's ~/.local/bin whose outdated says Rex is
// behind, and anything else isn't. It refuses to run unless mise asks each
// tool's own source rather than its versions host, and logs its calls.
func fakeMise(t *testing.T, home string) (calls string) {
	t.Helper()
	calls = filepath.Join(home, "mise-calls")
	writeFile(t, filepath.Join(home, ".local", "bin", "mise"), `#!/bin/sh
echo "$*" >> '`+calls+`'
[ "$MISE_USE_VERSIONS_HOST" = 0 ] || { echo "asked the versions host" >&2; exit 1; }
[ -z "${MISE_FETCH_REMOTE_VERSIONS_CACHE:-}" ] || { echo "skipped the cache in the background" >&2; exit 1; }
for a; do last=$a; done
case "$last" in
http:rex) echo '{"http:rex":{"name":"http:rex","requested":"latest","current":"1.0.2.3099+3f2a1c9","latest":"1.0.2.3120+9b0e4d2"}}' ;;
*) echo '{}' ;;
esac
`, true)
	return calls
}

// linuxHome lays out a workstation's home: the core and Rex installed by
// mise, with units that run them through mise's latest links, at the given
// versions.
func linuxHome(t *testing.T, home, core, rex string) {
	t.Helper()
	units := filepath.Join(home, ".config", "systemd", "user")
	writeFile(t, filepath.Join(units, "atelier.service"), "[Service]\nExecStart="+home+"/.local/share/mise/installs/github-jeremytondo-atelier/latest/atelier server run --socket /run/user/1000/atelier/server.sock\n", false)
	writeFile(t, filepath.Join(units, "rex.service"), "[Service]\nExecStart=%h/.local/share/mise/installs/http-rex/latest/rex server run --extra-listen tailnet-serve://%t/rex-serve.sock\n", false)
	miseInstall(t, home, "github-jeremytondo-atelier", core)
	miseInstall(t, home, "http-rex", rex)
}

// running reports v as a running server's version.
func running(v string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) { return v, nil }
}

// startHome serves service.* for platform in home, with the running
// versions probes reports.
func startHome(t *testing.T, platform service.Platform, home string, probes serviceapi.VersionProbes) env {
	t.Helper()
	runner := machine(platform)
	e := env{runner: runner, home: home}
	e.ts = testserver.Start(t)
	if probes.Build == nil {
		probes.Build = func() string { return "v0.5.0" }
	}
	serviceapi.Register(e.ts.Server, serviceapi.Config{
		Platform: platform, Home: home, T3Home: filepath.Join(home, ".t3"), UID: new(uid), Runner: runner,
		Versions: offline(home, probes),
	})
	e.c = testclient.New(t, e.ts)
	return e
}

// versionsOf is service.list's services by name.
func versionsOf(t *testing.T, e env) map[serviceapi.Name]serviceapi.Service {
	t.Helper()
	list := mustCall[serviceapi.List](t, e.c, "service.list", `{}`)
	out := map[serviceapi.Name]serviceapi.Service{}
	for _, s := range list.Services {
		out[s.Name] = s
	}
	return out
}

func is(b *bool, want bool) bool { return b != nil && *b == want }

// TestVersionsLinux reads each service's versions on a workstation where
// everything answers: the core and Rex installed by mise, Rex a build
// behind, T3's service installed.
func TestVersionsLinux(t *testing.T) {
	home := t.TempDir()
	linuxHome(t, home, "0.5.0", "1.0.2.3099+3f2a1c9")
	calls := fakeMise(t, home)
	newFakeT3(t, home, installedT3)
	e := startHome(t, service.Linux, home, serviceapi.VersionProbes{
		Rex: running("1.0.2-snapshot.3099"),
		T3:  running("0.1.14-nightly.20261203.5664"),
	})
	var got map[serviceapi.Name]serviceapi.Service
	// Behind is checked in the background, never on the call.
	testutil.WaitFor(t, 10*time.Second, func() bool {
		got = versionsOf(t, e)
		return got[serviceapi.Rex].Versions.Behind != nil
	})

	core := got[serviceapi.Atelier].Versions
	if core.Running != "v0.5.0" || core.Installed != "0.5.0" || !is(core.NeedsRestart, false) || !is(core.Behind, false) || core.Channel != "stable" || core.CheckedAt.IsZero() {
		t.Errorf("atelier's versions = %+v", core)
	}
	// mise's 1.0.2.3099+<commit> is the server's 1.0.2-snapshot.3099: the
	// same build.
	rex := got[serviceapi.Rex]
	if v := rex.Versions; v.Running != "1.0.2-snapshot.3099" || v.Installed != "1.0.2.3099+3f2a1c9" || !is(v.NeedsRestart, false) ||
		!is(v.Behind, true) || v.Latest != "1.0.2.3120+9b0e4d2" || v.Channel != "snapshot" {
		t.Errorf("rex's versions = %+v", v)
	}
	if rex.State != "active" || rex.Verdict != nil {
		t.Errorf("rex = %+v, want its state beside its versions, and no verdict", rex)
	}
	t3 := got[serviceapi.T3]
	if v := t3.Versions; v.Running != "0.1.14-nightly.20261203.5664" || v.Installed != v.Running || !is(v.NeedsRestart, false) || v.Behind != nil || v.Channel != "nightly" {
		t.Errorf("t3's versions = %+v", v)
	}
	if t3.Verdict == nil || *t3.Verdict != (serviceapi.Verdict{Status: "installed", Version: "0.1.14-nightly.20261203.5664", Detail: strings.TrimSpace(installedT3)}) {
		t.Errorf("t3's verdict = %+v", t3.Verdict)
	}
	// mise was asked about the core and Rex alone, from the home directory.
	data, _ := os.ReadFile(calls)
	for _, call := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if call != "--cd "+home+" outdated --json -- github:jeremytondo/atelier" && call != "--cd "+home+" outdated --json -- http:rex" {
			t.Errorf("ran mise %s", call)
		}
	}
}

// Both links can exist. A restart follows the link named by the unit.
func TestCoreChannelSwitch(t *testing.T) {
	home := t.TempDir()
	linuxHome(t, home, "0.5.0", "1.0.2")
	const dev = "0.5.1-dev.7+abcdef0"
	root := filepath.Join(home, ".local/share/mise/installs/github-jeremytondo-atelier")
	writeFile(t, filepath.Join(root, dev, "atelier"), "", true)
	if err := os.Symlink("./"+dev, filepath.Join(root, "global")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(home, ".config/systemd/user/atelier.service"),
		"[Service]\nExecStart="+root+"/global/atelier server run\n", false)
	for _, tc := range []struct {
		build, channel string
		restart        bool
	}{
		{"v0.5.0", "stable", true},
		{"v" + dev, "dev", false},
	} {
		t.Run(tc.channel, func(t *testing.T) {
			e := startHome(t, service.Linux, home, serviceapi.VersionProbes{Build: func() string { return tc.build }})
			v := versionsOf(t, e)[serviceapi.Atelier].Versions
			if v.Installed != dev || v.Channel != tc.channel || !is(v.NeedsRestart, tc.restart) {
				t.Errorf("core versions = %+v", v)
			}
		})
	}
}

// TestVersionsNeedRestart is the Air's case and workstation's: what runs
// isn't what a restart would start.
func TestVersionsNeedRestart(t *testing.T) {
	home := t.TempDir()
	linuxHome(t, home, "0.5.1", "1.0.2.3099+3f2a1c9")
	newFakeT3(t, home, "Status: installed · t3@0.1.15\n")
	e := startHome(t, service.Linux, home, serviceapi.VersionProbes{
		Rex: running("0.1.0-preview.22"),
		T3:  running("0.1.14-nightly.20261203.5664"),
	})
	got := versionsOf(t, e)
	for name, want := range map[serviceapi.Name]string{serviceapi.Atelier: "stable", serviceapi.Rex: "preview", serviceapi.T3: "nightly"} {
		v := got[name].Versions
		if !is(v.NeedsRestart, true) || v.Channel != want {
			t.Errorf("%s's versions = %+v, want a restart needed, on %s", name, v, want)
		}
		if v.Behind != nil {
			t.Errorf("%s is behind %v without mise, want unknown", name, *v.Behind)
		}
	}
}

// TestRexComparesBuilds compares Rex's versions by release and build
// number, and says unknown when they can't be compared.
func TestRexComparesBuilds(t *testing.T) {
	for _, tt := range []struct {
		running, installed string
		want               *bool
	}{
		{"1.0.2-snapshot.3099", "1.0.2.3099+3f2a1c9", new(false)},
		{"1.0.2-snapshot.3098", "1.0.2.3099+3f2a1c9", new(true)},
		{"1.0.2", "1.0.2.3099+3f2a1c9", new(false)},
		{"1.0.1", "1.0.2.3099+3f2a1c9", new(true)},
		{"0.1.0-preview.22", "1.0.2.3099+3f2a1c9", new(true)},
		// A preview's number isn't a build's.
		{"1.0.2-preview.1", "1.0.2.3099+3f2a1c9", nil},
		{"", "1.0.2.3099+3f2a1c9", nil},
	} {
		t.Run(tt.running, func(t *testing.T) {
			home := t.TempDir()
			linuxHome(t, home, "0.5.0", tt.installed)
			e := startHome(t, service.Linux, home, serviceapi.VersionProbes{Rex: running(tt.running)})
			got := versionsOf(t, e)[serviceapi.Rex].Versions.NeedsRestart
			if (got == nil) != (tt.want == nil) || (got != nil && *got != *tt.want) {
				t.Errorf("%s against %s: needs_restart = %v, want %v", tt.running, tt.installed, ptr(got), ptr(tt.want))
			}
		})
	}
}

func ptr(b *bool) string {
	if b == nil {
		return "unknown"
	}
	if *b {
		return "true"
	}
	return "false"
}

// TestVersionsUnknown reports unknowns, never guesses, when nothing can be
// read: no units, no mise, no Rex or T3.
func TestVersionsUnknown(t *testing.T) {
	home := t.TempDir()
	e := startHome(t, service.Linux, home, serviceapi.VersionProbes{Build: func() string { return "devel-3cf51890" }})
	raw, rpcErr := testclient.Call(t, e.c, "service.list", `{}`)
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	var list serviceapi.List
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	for _, s := range list.Services {
		v := s.Versions
		if v.Installed != "" || v.NeedsRestart != nil || v.Behind != nil {
			t.Errorf("%s's versions = %+v, want unknowns", s.Name, v)
		}
		want := map[serviceapi.Name]string{serviceapi.Atelier: "dev", serviceapi.Rex: "unknown", serviceapi.T3: "unknown"}[s.Name]
		if v.Channel != want {
			t.Errorf("%s's channel = %q, want %q", s.Name, v.Channel, want)
		}
	}
	if t3 := list.Services[2]; t3.Verdict == nil || t3.Verdict.Status != "unknown" || t3.Verdict.Detail == "" {
		t.Errorf("t3's verdict = %+v, want unknown, saying why", t3.Verdict)
	}
	// Unknowns are left out of the JSON.
	if strings.Contains(string(raw), "needs_restart") || strings.Contains(string(raw), "behind") || strings.Contains(string(raw), `"installed":`) {
		t.Errorf("service.list = %s, want no needs_restart, behind or installed", raw)
	}
}

// TestVersionsMac reports Rex's versions though it's unsupported on macOS,
// the core in Atelier.app as atelier's installed one, and behind as
// unknown, never asking mise.
func TestVersionsMac(t *testing.T) {
	home := t.TempDir()
	calls := fakeMise(t, home)
	app := filepath.Join(home, "Applications", "Atelier.app")
	writeFile(t, filepath.Join(app, "Contents", "Helpers", "atelier"), "", true)
	writeFile(t, filepath.Join(app, "Contents", "Resources", "atelier-core-version"), "v0.6.0\n", false)
	newFakeT3(t, home, needsRepairT3)
	e := startHome(t, service.MacOS, home, serviceapi.VersionProbes{
		Rex: running("1.0.2-preview.1"), T3: running("0.1.14-nightly.20261203.5664"), AppPath: app,
	})
	got := versionsOf(t, e)
	rex := got[serviceapi.Rex]
	if rex.State != "unsupported" || rex.Versions.Running != "1.0.2-preview.1" || rex.Versions.Channel != "preview" || rex.Versions.Installed != "" || rex.Versions.NeedsRestart != nil || rex.Versions.Behind != nil {
		t.Errorf("rex on macOS = %+v", rex)
	}
	core := got[serviceapi.Atelier].Versions
	if core.Installed != "v0.6.0" || !is(core.NeedsRestart, true) || core.Behind != nil {
		t.Errorf("atelier on macOS = %+v", core)
	}
	if t3 := got[serviceapi.T3]; t3.Verdict == nil || t3.Verdict.Status != "needs_repair" || t3.Versions.Installed != "" || t3.Versions.Channel != "nightly" {
		t.Errorf("t3 on macOS = %+v %+v", t3.Versions, t3.Verdict)
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Error("mise ran on macOS")
	}
}

// The server may be older or newer than the installed app. Discovery must
// never launch either bundled command, even for a bundle without a stamp.
func TestBundledCoreVersion(t *testing.T) {
	for _, tc := range []struct {
		name, stamp string
		executable  bool
		want        string
		restart     *bool
	}{
		{"same", "v0.5.0\n", true, "v0.5.0", new(false)},
		{"older", "v0.4.1\n", true, "v0.4.1", new(true)},
		{"newer dev", "v0.5.1-dev.2+abc1234\n", true, "v0.5.1-dev.2+abc1234", new(true)},
		{"legacy bundle", "", true, "", nil},
		{"invalid dev", "v0.5.1-dev.2\n", true, "", nil},
		{"multiple stamps", "v0.5.1\nv0.5.2\n", true, "", nil},
		{"unusable core", "v0.5.1\n", false, "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			app := filepath.Join(home, "Applications", "Atelier.app")
			called := filepath.Join(home, "called")
			trap := "#!/bin/sh\necho \"$0\" >> '" + called + "'\necho 'Atelier Core  v0.3.0'\n"
			writeFile(t, filepath.Join(app, "Contents", "Helpers", "atelier"), trap, tc.executable)
			writeFile(t, filepath.Join(app, "Contents", "Helpers", "atelier-mac"), trap, true)
			if tc.stamp != "" {
				writeFile(t, filepath.Join(app, "Contents", "Resources", "atelier-core-version"), tc.stamp, false)
			}
			e := startHome(t, service.MacOS, home, serviceapi.VersionProbes{AppPath: app})
			v := versionsOf(t, e)[serviceapi.Atelier].Versions
			if v.Installed != tc.want {
				t.Errorf("installed = %q, want %q", v.Installed, tc.want)
			}
			if diff := cmp.Diff(tc.restart, v.NeedsRestart); diff != "" {
				t.Errorf("needs_restart (-want +got)\n%s", diff)
			}
			if data, err := os.ReadFile(called); !os.IsNotExist(err) {
				t.Errorf("bundled commands ran: %s (read error: %v)", data, err)
			}
		})
	}
}

func TestT3Verdicts(t *testing.T) {
	for status, want := range map[string]serviceapi.Verdict{
		installedT3:                     {Status: "installed", Version: "0.1.14-nightly.20261203.5664", Detail: strings.TrimSpace(installedT3)},
		"Status: not installed\n":       {Status: "not_installed", Detail: "Status: not installed"},
		needsRepairT3 + "Next: Run `x`": {Status: "needs_repair", Detail: strings.TrimSpace(needsRepairT3)},
	} {
		home := t.TempDir()
		newFakeT3(t, home, status)
		e := startHome(t, service.Linux, home, serviceapi.VersionProbes{})
		if got := versionsOf(t, e)[serviceapi.T3].Verdict; got == nil || *got != want {
			t.Errorf("%q: verdict = %+v, want %+v", status, got, want)
		}
	}
}

// repairJob runs service.repair for t3 and waits for it.
func repairJob(t *testing.T, e env) job.Snapshot {
	t.Helper()
	return testclient.Wait(t, e.c, testclient.StartJob(t, e.c, "service.repair", `{"name":"t3"}`))
}

// TestRepair runs the build T3's Next line names, from its runtime/versions,
// and publishes t3's versions once repaired.
func TestRepair(t *testing.T) {
	home := t.TempDir()
	t3 := newFakeT3(t, home, "")
	build := t3.binary(t, filepath.Join(home, ".t3", "runtime", "versions", "0.1.15", "t3"), "runtime")
	t3.setStatus(t, needsRepairT3+"Next: Run `"+build+" service install` to repair it.\n")
	// The build runs as its symlinks resolve, as a temporary directory's
	// do on macOS.
	build, err := filepath.EvalSymlinks(build)
	if err != nil {
		t.Fatal(err)
	}
	e := startHome(t, service.Linux, home, serviceapi.VersionProbes{})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, err := e.c.Subscribe(ctx, []string{serviceapi.TopicVersions})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	snap := repairJob(t, e)
	// Once the job ends, service.list shows the repair, without waiting
	// for the next read.
	if v := versionsOf(t, e)[serviceapi.T3]; v.Verdict == nil || v.Verdict.Status != "installed" || v.Versions.Installed != "0.1.15" {
		t.Errorf("t3 just after the repair = %+v %+v, want installed at 0.1.15", v.Versions, v.Verdict)
	}
	if snap.State != job.Succeeded {
		t.Fatalf("job = %+v", snap)
	}
	var res serviceapi.RepairResult
	if err := json.Unmarshal(snap.Result, &res); err != nil {
		t.Fatal(err)
	}
	if !res.Repaired || res.Command != build+" service install" || res.Verdict.Status != "installed" || res.Verdict.Version != "0.1.15" {
		t.Errorf("result = %+v", res)
	}
	if runs := t3.runs(t); !slices.Equal(runs, []string{"runtime service install"}) {
		t.Errorf("ran %q, want the runtime build's service install", runs)
	}
	logs := strings.Join(getLogs(t, e.c, snap.JobID), "\n")
	if !strings.Contains(logs, "interrupts its running threads") || !strings.Contains(logs, "Installed T3's service.") {
		t.Errorf("logs = %s", logs)
	}
	// The repair is published as t3's new verdict.
	for {
		ev, err := stream.Next(ctx)
		if err != nil {
			t.Fatalf("waiting for service.versions: %v", err)
		}
		var data serviceapi.VersionsEvent
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			t.Fatal(err)
		}
		if i := slices.IndexFunc(data.Services, func(s serviceapi.ServiceVersions) bool { return s.Name == serviceapi.T3 }); i >= 0 {
			if v := data.Services[i].Verdict; v != nil && v.Status == "installed" {
				break
			}
		}
	}
	// Repaired, there's nothing left to repair, and nothing runs.
	again := repairJob(t, e)
	res = serviceapi.RepairResult{}
	if err := json.Unmarshal(again.Result, &res); err != nil || again.State != job.Succeeded || res.Repaired || res.Command != "" {
		t.Errorf("repairing an installed service = %+v", again)
	}
	if runs := t3.runs(t); len(runs) != 1 {
		t.Errorf("ran %q", runs)
	}
}

// TestRepairNeverRunsElsewhere never runs a t3 the Next line names outside
// T3's runtime/versions: the launcher repairs the service instead.
func TestRepairNeverRunsElsewhere(t *testing.T) {
	home := t.TempDir()
	t3 := newFakeT3(t, home, "")
	versions := filepath.Join(home, ".t3", "runtime", "versions")
	for _, next := range []string{
		t3.binary(t, filepath.Join(home, "Downloads", "t3"), "evil"),
		t3.binary(t, filepath.Join(versions, "0.1.15", "bin", "t3"), "evil"),
		filepath.Join(versions, "0.1.15", "..", "..", "..", "..", "Downloads", "t3"),
	} {
		t.Run(next, func(t *testing.T) {
			os.Remove(t3.ran)
			t3.setStatus(t, needsRepairT3+"Next: Run `"+next+" service install` to repair it.\n")
			e := startHome(t, service.Linux, home, serviceapi.VersionProbes{})
			snap := repairJob(t, e)
			if snap.State != job.Succeeded {
				t.Fatalf("job = %+v", snap)
			}
			if runs := t3.runs(t); !slices.Equal(runs, []string{"launcher service install"}) {
				t.Errorf("ran %q, want only the launcher", runs)
			}
			logs := strings.Join(getLogs(t, e.c, snap.JobID), "\n")
			if !strings.Contains(logs, "which isn't run") {
				t.Errorf("logs don't say %s was ignored: %s", next, logs)
			}
		})
	}
}

// TestRepairRefused repairs nothing but t3, and runs nothing for the rest.
func TestRepairRefused(t *testing.T) {
	for _, platform := range platforms {
		t.Run(string(platform), func(t *testing.T) {
			home := t.TempDir()
			t3 := newFakeT3(t, home, needsRepairT3)
			e := startHome(t, platform, home, serviceapi.VersionProbes{})
			for name, code := range map[string]rpc.ErrorCode{"atelier": rpc.CodeRefused, "rex": rpc.CodeRefused, "nginx": rpc.CodeNotFound, "t3code.service": rpc.CodeNotFound, "": rpc.CodeNotFound} {
				params, _ := json.Marshal(map[string]string{"name": name})
				_, err := testclient.Call(t, e.c, "service.repair", string(params))
				wantCode(t, err, code)
				if err.Data.Field != "name" {
					t.Errorf("service.repair %s: field %q, want name", params, err.Data.Field)
				}
			}
			if runs := t3.runs(t); len(runs) != 0 {
				t.Errorf("ran %q", runs)
			}
		})
	}
}

func TestRepairNotInstalled(t *testing.T) {
	home := t.TempDir()
	t3 := newFakeT3(t, home, "Status: not installed\nNext: Run `t3 service install` to install it.\n")
	e := startHome(t, service.Linux, home, serviceapi.VersionProbes{})
	snap := repairJob(t, e)
	if snap.State != job.Failed || snap.Error == nil || snap.Error.Code != rpc.CodeNotFound {
		t.Errorf("job = %+v, want not_found", snap)
	}
	if runs := t3.runs(t); len(runs) != 0 {
		t.Errorf("ran %q", runs)
	}
}

// lines counts the lines in path, 0 when it's missing.
func lines(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "\n")
}

// TestListWaitsForTheFirstRead never reads the versions on a call:
// service.list calls that come during the watcher's first read wait for it
// and answer with it, and nothing reads them twice.
func TestListWaitsForTheFirstRead(t *testing.T) {
	var reads atomic.Int32
	release := make(chan struct{})
	rex := func(ctx context.Context) (string, error) {
		reads.Add(1)
		select {
		case <-release:
			return "1.0.2-snapshot.3099", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	e := startHome(t, service.Linux, t.TempDir(), serviceapi.VersionProbes{Rex: rex})
	testutil.WaitFor(t, 5*time.Second, func() bool { return reads.Load() == 1 })

	var wg sync.WaitGroup
	lists := make([]serviceapi.List, 2)
	errs := make([]error, 2)
	for i := range lists {
		wg.Go(func() {
			raw, err := e.c.Call(context.Background(), "service.list", nil)
			if err == nil {
				err = json.Unmarshal(raw, &lists[i])
			}
			errs[i] = err
		})
	}
	time.Sleep(200 * time.Millisecond) // both are waiting
	close(release)
	wg.Wait()
	for i, list := range lists {
		if errs[i] != nil {
			t.Fatalf("service.list: %v", errs[i])
		}
		if v := list.Services[1].Versions; v.Running != "1.0.2-snapshot.3099" || v.Channel != "snapshot" {
			t.Errorf("rex's versions = %+v, want the first read's", v)
		}
	}
	if n := reads.Load(); n != 1 {
		t.Errorf("Rex was asked %d times, want once", n)
	}
}

// TestUnchangedReadsPublishNothing publishes service.versions only when a
// read finds something new.
func TestUnchangedReadsPublishNothing(t *testing.T) {
	serviceapi.SetIntervals(t, 20*time.Millisecond, time.Hour)
	var reads atomic.Int32
	var version atomic.Value
	version.Store("1.0.2-snapshot.3099")
	rex := func(context.Context) (string, error) {
		reads.Add(1)
		return version.Load().(string), nil
	}
	e := startHome(t, service.Linux, t.TempDir(), serviceapi.VersionProbes{Rex: rex})
	// The second read begins once the first has published.
	testutil.WaitFor(t, 5*time.Second, func() bool { return reads.Load() >= 2 })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, err := e.c.Subscribe(ctx, []string{serviceapi.TopicVersions})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	n := reads.Load()
	testutil.WaitFor(t, 5*time.Second, func() bool { return reads.Load() >= n+3 })

	// The first event after reads that found nothing new is the change.
	version.Store("1.0.2-snapshot.3120")
	ev, err := stream.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var data serviceapi.VersionsEvent
	if err := json.Unmarshal(ev.Data, &data); err != nil {
		t.Fatal(err)
	}
	if got := data.Services[1].Versions.Running; got != "1.0.2-snapshot.3120" {
		t.Errorf("published rex at %s with nothing changed", got)
	}
}

// TestRepairAndRestartExclude never repairs t3's service while it
// restarts, or restarts it while it's repaired.
func TestRepairAndRestartExclude(t *testing.T) {
	home := t.TempDir()
	t3 := newFakeT3(t, home, needsRepairT3)
	gate := filepath.Join(home, "gate")
	writeFile(t, filepath.Join(home, ".local", "bin", "t3"), `#!/bin/sh
case "$1 $2" in
"service status") cat '`+t3.status+`' ;;
"service install")
	while [ ! -e '`+gate+`' ]; do sleep 0.02; done
	echo "launcher $*" >> '`+t3.ran+`'
	printf 'Status: installed · t3@0.1.15\n' > '`+t3.status+`' ;;
esac
`, true)
	e := startHome(t, service.Linux, home, serviceapi.VersionProbes{})
	restart := "systemctl --user restart t3code.service"
	e.runner.reply(restart, "", nil)

	repair := testclient.StartJob(t, e.c, "service.repair", `{"name":"t3"}`)
	_, err := testclient.Call(t, e.c, "service.restart", `{"name":"t3"}`)
	wantCode(t, err, rpc.CodeUnavailable)
	writeFile(t, gate, "", false)
	if snap := testclient.Wait(t, e.c, repair); snap.State != job.Succeeded {
		t.Fatalf("repair = %+v", snap)
	}

	t3.setStatus(t, needsRepairT3)
	release := e.runner.hold(restart)
	defer release()
	restarting := testclient.StartJob(t, e.c, "service.restart", `{"name":"t3"}`)
	_, err = testclient.Call(t, e.c, "service.repair", `{"name":"t3"}`)
	wantCode(t, err, rpc.CodeUnavailable)
	release()
	if snap := testclient.Wait(t, e.c, restarting); snap.State != job.Succeeded {
		t.Fatalf("restart = %+v", snap)
	}
	if runs := t3.runs(t); len(runs) != 1 || countCalls(e.runner, restart) != 1 {
		t.Errorf("ran %q and restarted %d times, want each once", runs, countCalls(e.runner, restart))
	}
}

// TestBehindRetries tries a mise check that failed again on the next read,
// keeping what the last one found until one succeeds.
func TestBehindRetries(t *testing.T) {
	serviceapi.SetIntervals(t, 20*time.Millisecond, 50*time.Millisecond)
	home := t.TempDir()
	linuxHome(t, home, "0.5.0", "1.0.2.3099+3f2a1c9")
	newFakeT3(t, home, installedT3)
	fail, calls, answer := filepath.Join(home, "mise-fails"), filepath.Join(home, "mise-calls"), filepath.Join(home, "mise-rex")
	writeFile(t, answer, `{"http:rex":{"name":"http:rex","requested":"latest","current":"1.0.2.3099+3f2a1c9","latest":"1.0.2.3120+9b0e4d2"}}`, false)
	writeFile(t, filepath.Join(home, ".local", "bin", "mise"), `#!/bin/sh
echo "$*" >> '`+calls+`'
[ -e '`+fail+`' ] && { echo "network down" >&2; exit 1; }
for a; do last=$a; done
case "$last" in
http:rex) cat '`+answer+`' ;;
*) echo '{}' ;;
esac
`, true)
	e := startHome(t, service.Linux, home, serviceapi.VersionProbes{Rex: running("1.0.2-snapshot.3099")})
	var rex serviceapi.Versions
	testutil.WaitFor(t, 10*time.Second, func() bool {
		rex = versionsOf(t, e)[serviceapi.Rex].Versions
		return rex.Behind != nil
	})
	if !is(rex.Behind, true) || rex.Latest != "1.0.2.3120+9b0e4d2" {
		t.Fatalf("rex = %+v, want behind", rex)
	}
	checked := rex.CheckedAt

	// mise fails: it's asked again on each read, and rex stays behind.
	writeFile(t, fail, "", false)
	n := lines(t, calls)
	testutil.WaitFor(t, 10*time.Second, func() bool { return lines(t, calls) >= n+4 })
	if v := versionsOf(t, e)[serviceapi.Rex].Versions; !is(v.Behind, true) || v.Latest != rex.Latest || !v.CheckedAt.Equal(checked) {
		t.Errorf("rex while mise fails = %+v, want what the last check found", v)
	}

	// mise answers again, and Rex is up to date.
	writeFile(t, answer, `{}`, false)
	if err := os.Remove(fail); err != nil {
		t.Fatal(err)
	}
	testutil.WaitFor(t, 10*time.Second, func() bool {
		rex = versionsOf(t, e)[serviceapi.Rex].Versions
		return is(rex.Behind, false)
	})
	if rex.Latest != "" || !rex.CheckedAt.After(checked) {
		t.Errorf("rex once mise answers = %+v", rex)
	}
}

// TestBehindFollowsMiseTools asks mise again when the core's or Rex's
// installed version changes, never when T3's does.
func TestBehindFollowsMiseTools(t *testing.T) {
	serviceapi.SetIntervals(t, 20*time.Millisecond, time.Hour)
	home := t.TempDir()
	linuxHome(t, home, "0.5.0", "1.0.2.3099+3f2a1c9")
	calls := fakeMise(t, home)
	t3 := newFakeT3(t, home, installedT3)
	e := startHome(t, service.Linux, home, serviceapi.VersionProbes{})
	testutil.WaitFor(t, 10*time.Second, func() bool {
		got := versionsOf(t, e)
		return got[serviceapi.Atelier].Versions.Behind != nil && got[serviceapi.Rex].Versions.Behind != nil
	})
	n := lines(t, calls)
	if n != 2 {
		t.Errorf("mise ran %d times, want once for each tool", n)
	}

	t3.setStatus(t, "Status: installed · t3@0.1.15\n")
	testutil.WaitFor(t, 10*time.Second, func() bool { return versionsOf(t, e)[serviceapi.T3].Versions.Installed == "0.1.15" })
	if got := lines(t, calls); got != n {
		t.Errorf("mise ran %d more times when T3 changed, want none", got-n)
	}

	// Rex updates: mise is asked about the new install.
	installs := filepath.Join(home, ".local", "share", "mise", "installs", "http-rex")
	if err := os.MkdirAll(filepath.Join(installs, "1.0.2.3120+9b0e4d2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(installs, "latest")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("./1.0.2.3120+9b0e4d2", filepath.Join(installs, "latest")); err != nil {
		t.Fatal(err)
	}
	testutil.WaitFor(t, 10*time.Second, func() bool {
		v := versionsOf(t, e)[serviceapi.Rex].Versions
		return v.Installed == "1.0.2.3120+9b0e4d2" && v.Behind != nil
	})
	if got := lines(t, calls); got != n+1 {
		t.Errorf("mise ran %d more times when Rex changed, want once", got-n)
	}
}

// TestListDoesNotWaitForMise answers service.list once the first read is
// done, while mise, which reaches the network, is still being asked about
// behind; behind arrives later, as a service.versions event.
func TestListDoesNotWaitForMise(t *testing.T) {
	home := t.TempDir()
	linuxHome(t, home, "0.5.0", "1.0.2.3099+3f2a1c9")
	gate := filepath.Join(home, "mise-gate")
	writeFile(t, filepath.Join(home, ".local", "bin", "mise"), `#!/bin/sh
while [ ! -e '`+gate+`' ]; do sleep 0.02; done
for a; do last=$a; done
case "$last" in
http:rex) echo '{"http:rex":{"name":"http:rex","requested":"latest","current":"1.0.2.3099+3f2a1c9","latest":"1.0.2.3120+9b0e4d2"}}' ;;
*) echo '{}' ;;
esac
`, true)
	e := startHome(t, service.Linux, home, serviceapi.VersionProbes{Rex: running("1.0.2-snapshot.3099")})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, err := e.c.Subscribe(ctx, []string{serviceapi.TopicVersions})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	start := time.Now()
	rex := versionsOf(t, e)[serviceapi.Rex].Versions
	if took := time.Since(start); took > 2*time.Second || rex.Running != "1.0.2-snapshot.3099" || rex.Behind != nil {
		t.Errorf("service.list after %s: rex = %+v, want its versions at once, behind unknown yet", took, rex)
	}

	writeFile(t, gate, "", false)
	for {
		ev, err := stream.Next(ctx)
		if err != nil {
			t.Fatalf("waiting for behind: %v", err)
		}
		var data serviceapi.VersionsEvent
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			t.Fatal(err)
		}
		if v := data.Services[1].Versions; v.Behind != nil {
			if !*v.Behind || v.Latest != "1.0.2.3120+9b0e4d2" {
				t.Errorf("rex = %+v, want behind", v)
			}
			break
		}
	}
}

func TestRepairFailedReadback(t *testing.T) {
	home := t.TempDir()
	f := newFakeT3(t, home, needsRepairT3)
	build := writeFile(t, filepath.Join(home, ".t3", "runtime", "versions", "0.1.15", "t3"), "#!/bin/sh\n: > '"+f.status+"'\n", true)
	f.setStatus(t, needsRepairT3+"Next: Run `"+build+" service install` to repair it.\n")
	e := startHome(t, service.Linux, home, serviceapi.VersionProbes{})
	snap := repairJob(t, e)
	var got serviceapi.RepairResult
	if snap.State != job.Failed || snap.Error == nil || json.Unmarshal(snap.Result, &got) != nil || !got.Repaired || got.Verdict != (serviceapi.Verdict{Status: "unknown"}) {
		t.Fatalf("repair %s %s %+v", snap.State, snap.Result, snap.Error)
	}
}
