package serviceapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/macapp"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/service"
	"github.com/jeremytondo/atelier/internal/serviceapi"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testclient"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
)

func startUpdate(t *testing.T, e env) string {
	t.Helper()
	return testclient.StartJob(t, e.c, serviceapi.UpdateMethod, fmt.Sprintf(`{"host_id":%q}`, e.ts.HostID()))
}

func TestMacUpdate(t *testing.T) {
	for _, tc := range []string{"stable", "dev", "ambiguous", "unmanaged", "mismatch", "failure"} {
		t.Run(tc, func(t *testing.T) {
			name, manager := "jeremytondo/tap/atelier", "mise"
			if tc == "dev" {
				name += "@dev"
			}
			if tc == "unmanaged" {
				manager = "brew"
			}
			cask := fmt.Sprintf(`{"package":%q,"managed_by":%q,"requested_version":"latest","desired_state":"present","state":"installed","installed_version":"0.3.1,BUILD"}`, name, manager)
			if tc == "ambiguous" {
				cask += "," + strings.Replace(cask, "tap/atelier", "tap/atelier@dev", 1)
			}
			const core = "v0.5.1-dev.47+abcdef0"
			var home string
			report := func(context.Context) (macapp.Report, error) {
				build := "360"
				if _, err := os.Stat(filepath.Join(home, "upgrade")); err == nil && tc != "mismatch" {
					build = "361"
				}
				return macapp.Report{Versions: macapp.Versions{Installed: &macapp.Build{Version: "0.3.1", Build: build, Core: core}}}, nil
			}
			f := machine(service.MacOS)
			e := startWith(t, f, serviceapi.Config{Platform: service.MacOS, MacReport: report, Versions: serviceapi.VersionProbes{Build: func() string { return core }}})
			home = e.home
			app := filepath.Join(home, "Applications/Atelier.app/Contents")
			writeFile(t, filepath.Join(app, "Helpers/atelier"), "", true)
			writeFile(t, filepath.Join(app, "Resources/atelier-core-version"), core, false)
			writeFile(t, filepath.Join(home, ".local/bin/mise"), `#!/bin/sh
set -eu
test "$1" = --cd && test "$2" -ef . || exit 1
shift 2
case "$*" in
"bootstrap packages status --json")
    build=360
    if test -e upgrade; then build=361; fi
    echo '{"brew-cask":{"available":true,"packages":[`+cask+`]}}' | sed "s/BUILD/$build/g" ;;
"bootstrap packages upgrade --yes brew-cask:`+name+`")
    echo "$*" >> upgrade
    if test "`+tc+`" = failure; then exit 1; fi ;;
*) exit 2 ;;
esac
`, true)
			_, err := testclient.Call(t, e.c, serviceapi.UpdateMethod, `{"host_id":"replacement"}`)
			wantCode(t, err, rpc.CodeRefused)
			_, err = testclient.Call(t, e.c, serviceapi.UpdateMethod, fmt.Sprintf(`{"host_id":%q,"package":"other"}`, e.ts.HostID()))
			wantCode(t, err, rpc.CodeBadRequest)
			result := testclient.Wait(t, e.c, startUpdate(t, e))
			data, _ := os.ReadFile(filepath.Join(home, "upgrade"))
			if tc == "ambiguous" || tc == "unmanaged" {
				if len(data) != 0 || result.Error == nil || result.Error.Code != rpc.CodeNotSupported {
					t.Fatalf("unexpected upgrade %q %+v", data, result)
				}
				return
			}
			if strings.Count(string(data), "\n") != 1 || countCalls(f, selfRestart[service.MacOS]) != 0 {
				t.Fatalf("upgrade %q, service calls %v, result %+v", data, f.Calls(), result)
			}
			if tc == "failure" || tc == "mismatch" {
				if result.State != job.Failed {
					t.Fatalf("unverified installation %+v", result)
				}
				return
			}
			var got serviceapi.UpdateResult
			if result.State != job.Succeeded || json.Unmarshal(result.Result, &got) != nil || got.PreviousApp.Build != "360" || got.App.Build != "361" || got.Installed != core {
				t.Fatalf("update %+v %s", result, result.Result)
			}
		})
	}
}

func TestCoreUpdate(t *testing.T) {
	t.Setenv("MISE_CONFIG_DIR", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	const next = "0.5.1-dev.7+abcdef0"
	for _, tc := range []string{"success", "revision 9", "unchanged", "wrong build", "legacy", "no effect"} {
		t.Run(tc, func(t *testing.T) {
			f := machine(service.Linux)
			f.reply(selfRestart[service.Linux], "", nil)
			build := func() string { return "v0.5.0" }
			e := startWith(t, f, serviceapi.Config{Platform: service.Linux, Home: testutil.SymlinkHome(t), SelfRestartDelay: time.Millisecond, SelfRestartWait: time.Hour, Versions: serviceapi.VersionProbes{Build: build}})
			dir := filepath.Join(e.home, ".local/share/mise/installs/github-jeremytondo-atelier")
			writeFile(t, filepath.Join(dir, "0.5.0/atelier"), "", true)
			writeFile(t, filepath.Join(dir, next, "atelier"), "", true)
			if err := os.Symlink("0.5.0", filepath.Join(dir, "global")); err != nil {
				t.Fatal(err)
			}
			link := "global"
			if tc == "legacy" {
				link = "latest"
			}
			writeFile(t, filepath.Join(e.home, ".config/systemd/user/atelier.service"), "[Service]\nExecStart="+dir+"/"+link+"/atelier server run\n", false)
			writeFile(t, filepath.Join(e.home, ".local/bin/mise"), `#!/bin/sh
set -eu
test "$1" = --cd && test "$2" -ef . || exit 1
test "$MISE_CONFIG_DIR" = "$(pwd -P)/.config/mise" && test "$MISE_USE_VERSIONS_HOST" = 0 || exit 41
shift 2
link=.local/share/mise/installs/github-jeremytondo-atelier/global
case "$*" in
"ls --global --json")
    printf '{"github:jeremytondo/atelier":[{"requested_version":"latest","installed":true,"active":true,"version":"%s"}]}\n' "$(readlink "$link")" ;;
"--yes upgrade --global -- github:jeremytondo/atelier")
    echo "$*" >> upgrade
    if test "`+tc+`" != "no effect"; then ln -sfn `+next+` "$link"; fi ;;
"outdated --json --global -- github:jeremytondo/atelier")
    if test "`+tc+`" = unchanged; then echo '{}'; else
        echo '{"github:jeremytondo/atelier":{"requested":"latest","current":"0.5.0","latest":"`+next+`"}}'
    fi ;;
outdated*) echo '{}' ;;
*) exit 2 ;;
esac
`, true)
			id := startUpdate(t, e)
			if tc == "legacy" || tc == "unchanged" || tc == "no effect" {
				got := testclient.Wait(t, e.c, id)
				want := map[string]job.State{"no effect": job.Failed, "legacy": job.Failed, "unchanged": job.Succeeded}
				if got.State != want[tc] || countCalls(f, selfRestart[service.Linux]) != 0 {
					t.Fatalf("job %+v error %+v", got, got.Error)
				}
				return
			}
			testutil.WaitFor(t, 5*time.Second, func() bool { return countCalls(f, selfRestart[service.Linux]) == 1 })
			e.ts.Stop(t)
			if tc == "revision 9" {
				// Reproduce the previous on-disk contract before starting the replacement.
				path := filepath.Join(e.ts.Dir, "jobs.json")
				data, err := os.ReadFile(path)
				if err != nil || !strings.Contains(string(data), serviceapi.UpdateMethod) {
					t.Fatal("missing saved update", err)
				}
				if err := os.WriteFile(path, []byte(strings.ReplaceAll(string(data), serviceapi.UpdateMethod, "service.update")), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if tc == "success" || tc == "revision 9" {
				build = func() string { return "v" + next }
			}
			again := testserver.StartWith(t, testserver.Options{Dir: e.ts.Dir, Configure: func(srv *server.Server) {
				serviceapi.Register(srv, serviceapi.Config{Platform: service.Linux, Home: e.home, Runner: f, Versions: offline(e.home, serviceapi.VersionProbes{Build: build})})
			}})
			got := testclient.Wait(t, testclient.New(t, again), id)
			if tc == "revision 9" && (got.Kind != "service.update" || got.HostID != again.HostID()) {
				t.Fatal(got)
			}
			want := job.Succeeded
			if tc == "wrong build" {
				want = job.Failed
			}
			data, _ := os.ReadFile(filepath.Join(e.home, "upgrade"))
			if got.State != want || got.Verification == nil || got.Verification.ExpectedVersion != next || got.Verification.Instance != again.InstanceID() || strings.Count(string(data), "\n") != 1 || countCalls(f, selfRestart[service.Linux]) != 1 {
				t.Fatalf("upgrade %q job %+v", data, got)
			}
		})
	}
}

func TestVersionWithoutManager(t *testing.T) {
	e := startWith(t, machine(service.Linux), serviceapi.Config{Platform: "unsupported", Versions: serviceapi.VersionProbes{Build: func() string { return "v1.2.3" }}})
	v := mustCall[serviceapi.AtelierVersion](t, e.c, "atelier.version", "{}")
	if v.Core.Running != "v1.2.3" || v.Core.Channel != "stable" || v.Mac != nil {
		t.Fatal(v)
	}
	if _, err := testclient.Call(t, e.c, "service.list", "{}"); err == nil {
		t.Fatal("test unexpectedly has a service manager")
	}
}
