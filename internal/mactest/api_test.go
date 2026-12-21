package mactest

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testclient"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
)

// Exercise real RPC, job admission, cancellation, subprocess arguments and
// teardown with a fake Tart. No host tool or VM is needed.
const fakeTart = `#!/bin/sh
set -eu
test "$HOME" = "$TART_HOME"
test "$TART_NO_AUTO_PRUNE" = 1
test -z "${GH_TOKEN:-}"
mkdir -p cache tmp ../fake
cd ../fake
printf '%s\n' "$*" >> ../calls
case "${3:-}" in
 /bin/ps|/Applications/*) ;;
 *) echo sensitive-diagnostic >&2 ;;
esac
pause() {
  if [ -e "../pause-$1" ]; then
    touch ../paused
    while [ -e "../pause-$1" ]; do sleep 0.01; done
  fi
}
case "$*" in
` + fakeActions + fakeArtifact + `
 "exec probe /usr/bin/env PEEKABOO_NO_REMOTE=1 /opt/homebrew/bin/peekaboo app list --include-hidden --include-background --no-remote --json")
  if [ -e ../empty-inventory ]; then
    echo '{"success":true,"data":{"apps":[]}}'
  elif [ -e ../prior-editor ] || { [ -e opened ] && [ ! -e quit ]; }; then
    start=80; active=true
    if [ -e readback ]; then
      active=false
      if [ -e ../new-editor ]; then start=81; fi
    fi
    printf '{"success":true,"data":{"apps":[{"pid":42,"bundle_id":"com.apple.TextEdit","process_start_identity_decimal":"%s","is_active":%s}]}}\n' "$start" "$active"
  elif [ ! -e launched ]; then
    echo '{"success":true,"data":{"apps":[{"pid":99,"bundle_id":"com.apple.finder"}]}}'
  else
    start=100
    if { [ -e ../replaced-process ] && [ -e initial-capture ]; } || { [ -e ../denied-replaced ] && [ -e refusal ]; }; then start=101; fi
    printf '{"success":true,"data":{"apps":[{"pid":123,"bundle_id":"com.example.Demo","process_start_identity_decimal":"%s"}]}}\n' "$start"
  fi ;;
 "exec probe /usr/bin/open -a TextEdit /tmp/atelier-"*".txt") test ! -e opened; touch opened ;;
 "exec probe /bin/ps -ww -p 42 -o comm=")
  if [ -e quit ]; then
    if [ -e ../stale-pid ]; then echo /other; else touch exit-verified; fi
    exit 1
  fi
  echo /System/Applications/TextEdit.app/Contents/MacOS/TextEdit ;;
 "exec probe /usr/bin/env PEEKABOO_NO_REMOTE=1 /opt/homebrew/bin/peekaboo see --pid 42 --capture-engine sck --no-remote --json")
  value=$(cat typed 2>/dev/null || true)
  if [ -n "$value" ]; then touch readback; fi
  printf '{"success":true,"target_receipt":{"pid":42,"process_start_identity_decimal":"80","window_id":24},"data":{"ui_elements":[{"ax_role":"AXTextArea","value":"%s"}]}}\n' "$value" ;;
 "exec probe /usr/bin/env PEEKABOO_NO_REMOTE=1 /opt/homebrew/bin/peekaboo type "*" --pid 42 --foreground --input-strategy synthOnly --accept-dispatched --no-remote --json")
  test ! -e typed
  if [ ! -e ../no-input ]; then echo "$7" > typed; fi
  if [ -e ../type-conflict ]; then
    echo '{"success":true,"target_receipt":{"pid":43,"process_start_identity_decimal":"80"}}'
  elif [ -e ../wrong-type-window ]; then
    echo '{"success":true,"target_receipt":{"pid":42,"process_start_identity_decimal":"80","window_id":25}}'
  elif [ -e ../type-refused ]; then
    echo '{"success":true,"outcome":{"state":"refused"}}'
  else
    echo '{"success":true,"outcome":{"state":"dispatched_unverified"}}'
  fi ;;
 "exec probe /usr/bin/env PEEKABOO_NO_REMOTE=1 /opt/homebrew/bin/peekaboo app quit --pid 42 --expected-process-start-identity 80 --force --no-remote --json")
  test -e readback
  test ! -e launched
  test ! -e quit
  touch quit
  start=80
  if [ -e ../wrong-quit ]; then start=81; fi
  printf '{"success":true,"effect":"confirmed","outcome":{"state":"confirmed_change"},"data":{"action":"quit","force":true,"results":[{"pid":42,"process_start_identity_decimal":"%s","success":true}]}}\n' "$start" ;;

 "set probe --display 1440x900px --no-display-refit --random-mac")
   test ! -L "$TART_HOME/vms/source"
   for name in config.json nvram.bin disk.img; do
     cmp "$TART_HOME/vms/probe/$name" "../vms/golden/$name"
   done
   pause set
   ;;
 "run --net-fd=3 --no-audio --no-clipboard --no-graphics probe"|"run --no-audio --no-clipboard --no-graphics probe")
   test ! -f ../fail-run
   if [ "$2" = --net-fd=3 ]; then printf 'discard me' >&3; fi
   touch booted
   if [ -e ../exit-run ] || [ -e ../pause-shutdown ]; then
     trap 'pause shutdown; exit 0' INT
     while [ ! -e ../exit-now ]; do sleep 0.01; done
     exit 42
   fi
   exec /bin/sleep 60
   ;;
 "exec probe /bin/launchctl managername")
   while [ ! -e booted ]; do sleep 0.01; done
   if [ -e ../busy ]; then exec /bin/sleep 60; fi
   pause aqua
   echo Aqua ;;
 "exec probe /usr/bin/sw_vers -productVersion") echo 27.0 ;;
 "exec probe /usr/bin/csrutil status") echo 'System Integrity Protection status: enabled.' ;;
 "exec probe /usr/sbin/spctl --status") echo 'assessments enabled' ;;
 "exec probe /usr/bin/sips -g pixelWidth -g pixelHeight "*)
   test "$8" = "$(cat captured)"
   if [ -e ../capture-retry ]; then test "$8" != "$(cat failed-capture)"; fi
   if [ -e ../wrong-size ]; then
     printf 'pixelWidth: 1440\npixelHeight: 901\n'
   else
     printf 'pixelWidth: 1440\npixelHeight: 900\n'
   fi ;;
 "exec probe /usr/bin/touch "*) ;;
 "exec probe /usr/bin/env PEEKABOO_NO_REMOTE=1 /opt/homebrew/bin/peekaboo "*" --no-remote --json")
   shift 5
   case "$*" in
    "permissions status --no-remote --json")
      if [ -e ../denied ]; then
        echo '{"success":true,"data":{"source":"bridge","permissions":[]}}'
      else
        echo '{"success":true,"data":{"source":"local","permissions":[{"name":"Screen Recording","isGranted":true},{"name":"Accessibility","isGranted":true},{"name":"Event Synthesizing","isGranted":true}]}}'
      fi ;;
    "screen list --no-remote --json")
      echo '{"success":true,"data":{"screens":[{"resolution":{"width":1440,"height":900}}]}}' ;;
    "see --mode screen --screen-index 0 --capture-engine sck --format png --path "*".png --no-elements --no-remote --json")
      if [ -e ../capture-retry ] && [ ! -e failed-capture ]; then
        echo "${11}" > failed-capture
        echo '{"success":false,"error":"sensitive-diagnostic"}'
        exit 0
      fi
      echo "${11}" > captured
      echo '{"success":true}' ;;
    *) exit 2 ;;
   esac ;;
 *) exit 2 ;;
esac
`

func write(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T) (*host, *client.Client, string, *rpc.Registry) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GH_TOKEN", "must-not-inherit")
	ts := testserver.Start(t)
	h := &host{home: home, supported: true, cloneFile: fakeClone, verify: func(_ context.Context, path string) bool {
		return !absent(path) && strings.HasSuffix(path, "/installs/tart/2.43.0/tart.app/Contents/MacOS/tart")
	}}
	h.register(ts.Server)
	setupFakeTart(t, h)
	write(t, filepath.Join(home, ".config/atelier/mac-test.json"), `{"host_id":"`+h.id+`","base":"golden"}`)
	return h, testclient.New(t, ts), `{"host_id":"` + h.id + `"}`, ts.Registry()
}

func setupFakeTart(t *testing.T, h *host) {
	t.Helper()
	write(t, h.tart, fakeTart)
	if err := os.Chmod(h.tart, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range vmNames {
		write(t, filepath.Join(h.home, ".tart/vms/golden", name), `{"os":"darwin"}`)
	}
}

func TestAdmission(t *testing.T) {
	h, c, p, _ := fixture(t)
	path := filepath.Join(h.home, ".config/atelier/mac-test.json")
	wantError := func(args string, code rpc.ErrorCode) {
		t.Helper()
		if _, err := testclient.Call(t, c, validate, args); err == nil || err.Data.Code != code {
			t.Fatalf("wanted %s, got %v", code, err)
		}
	}
	wantError(`{"host_id":"someone-else"}`, rpc.CodeRefused)
	wantError(`{"host_id":"`+h.id+`","base":"other"}`, rpc.CodeBadRequest)
	wantError(`{}`, rpc.CodeBadRequest)
	for _, data := range []string{
		`{"host_id":"other","base":"golden"}`,
		`{"host_id":"` + h.id + `","base":"ghcr.io/private/image"}`,
		`{"host_id":"` + h.id + `","base":".."}`,
		`{"host_id":"` + h.id + `","base":"other","base":"golden"}`,
	} {
		write(t, path, data)
		wantError(p, rpc.CodeRefused)
	}
	write(t, path, `{"host_id":"`+h.id+`","base":"golden"}`)
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	wantError(p, rpc.CodeRefused)
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(h.tart, h.tart+".missing"); err != nil {
		t.Fatal(err)
	}
	wantError(p, rpc.CodeUnavailable)
	if err := os.Rename(h.tart+".missing", h.tart); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(h.home, ".tart/vms/golden/state.vzvmsave"), "")
	wantError(p, rpc.CodeUnavailable)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	wantError(p, rpc.CodeRefused)
	if !absent(h.workspace) || !absent(filepath.Join(h.home, ".tart/calls")) {
		t.Fatal("mutated before admission")
	}
}

// Validation and pull may open TextEdit for the typing check. Only a
// session may install or launch the assessed app.
func checkNoAppInstallOrLaunch(t *testing.T, trace string) {
	t.Helper()
	for line := range strings.Lines(trace) {
		if strings.HasPrefix(line, "exec probe /bin/mv ") ||
			strings.HasPrefix(line, "exec probe /usr/bin/open ") && !strings.HasPrefix(line, "exec probe /usr/bin/open -a TextEdit ") {
			t.Fatalf("unexpected guest command: %s", line)
		}
	}
}

func TestValidation(t *testing.T) {
	for _, tc := range []struct{ flag, failed string }{
		{"", ""}, {"capture-retry", ""}, {"wrong-size", "screen_capture_1440x900"},
		{"fail-clone", "clone"}, {"fail-run", "guest_agent_aqua"}, {"denied", "peekaboo_permissions"},
	} {
		t.Run("validate-"+tc.flag, func(t *testing.T) {
			h, c, p, _ := fixture(t)
			raw, e := testclient.Call(t, c, "mac_test.status", "")
			if e != nil {
				t.Fatal(e)
			}
			testutil.SameJSON(t, "available", raw, `{"host_id":"`+h.id+`","ready_to_validate":true,"busy":false}`)
			if tc.flag != "" {
				write(t, filepath.Join(h.home, ".tart", tc.flag), "")
			}
			id := testclient.StartJob(t, c, validate, p)
			snap := testclient.Wait(t, c, id)
			var r result
			if json.Unmarshal(snap.Result, &r) != nil || r.DeveloperIDAssessment != "not_tested" || !r.Clean || r.Failed != tc.failed || !absent(h.workspace) || snap.LogLines != 0 {
				t.Fatalf("bad evidence %+v %s", snap, snap.Result)
			}
			calls, err := os.ReadFile(filepath.Join(h.home, ".tart/calls"))
			if err != nil && !(tc.flag == "fail-clone" && os.IsNotExist(err)) {
				t.Fatal(err)
			}
			if (tc.flag == "fail-run") != (r.TartExit != nil) {
				t.Fatalf("incorrect Tart exit evidence %s", snap.Result)
			}
			trace := string(calls)
			checkNoAppInstallOrLaunch(t, trace)
			if strings.Contains(trace, "clone ") || strings.Count(trace, "set probe ") > 1 || strings.Count(trace, "run --net-fd") > 1 || absent(filepath.Join(h.home, ".tart/vms/golden/disk.img")) {
				t.Fatalf("unexpected changes: %s", trace)
			}
			if tc.flag == "capture-retry" && (strings.Count(trace, "see --mode screen ") != 2 || strings.Count(trace, "/usr/bin/sips ") != 1) {
				t.Fatalf("expected fresh capture and one size check: %s", trace)
			}
			if tc.failed == "" {
				if snap.State != job.Succeeded || len(r.Passed) == 0 || r.Passed[len(r.Passed)-1] != "textedit_exit" || strings.Count(trace, "/usr/bin/open -a TextEdit ") != 1 || strings.Count(trace, "peekaboo type ") != 1 || strings.Count(trace, "see --pid 42 ") != 2 || strings.Count(trace, "app quit --pid 42 ") != 1 || absent(filepath.Join(h.home, ".tart/fake/exit-verified")) {
					t.Fatalf("%+v %s", snap, trace)
				}
			} else if snap.State != job.Failed || strings.Contains(trace, "/usr/bin/open -a TextEdit ") || strings.Contains(trace, "peekaboo type ") {
				t.Fatalf("%+v %s", snap, trace)
			}
		})
	}
}

func TestBusyCancellationAndAbandonedWorkspace(t *testing.T) {
	h, c, p, reg := fixture(t)
	write(t, filepath.Join(h.home, ".tart/busy"), "")
	id := testclient.StartJob(t, c, validate, p)
	testutil.WaitFor(t, 3*time.Second, func() bool { return !absent(filepath.Join(h.home, ".tart/fake/booted")) })
	if _, err := testclient.Call(t, c, validate, p); err == nil || err.Data.Code != rpc.CodeUnavailable {
		t.Fatalf("second validation: %v", err)
	}
	raw, err := testclient.Call(t, c, "mac_test.status", "")
	if err != nil || !strings.Contains(string(raw), `"busy":true`) {
		t.Fatalf("%s %v", raw, err)
	}
	for method, args := range map[string]string{validate: p, "mac_test.status": "{}", "job.cancel": `{"job_id":"` + id + `"}`} {
		if _, err := reg.Call(context.Background(), method, json.RawMessage(args)); err == nil || rpc.AsError(err).Data.Code != rpc.CodeRefused {
			t.Fatalf("%s allowed without peer credentials: %v", method, err)
		}
	}
	if _, err := testclient.Call(t, c, "job.cancel", `{"job_id":"`+id+`"}`); err != nil {
		t.Fatal(err)
	}
	snap := testclient.Wait(t, c, id)
	if snap.State != job.Canceled || !absent(h.workspace) || !strings.Contains(string(snap.Result), `"clean":true`) {
		t.Fatalf("cancel: %+v", snap)
	}
	marker := filepath.Join(h.workspace, "foreign")
	write(t, marker, "")
	if _, err := testclient.Call(t, c, validate, p); err == nil || err.Data.Code != rpc.CodeUnavailable || absent(marker) {
		t.Fatalf("adopted workspace: %v", err)
	}
}

func TestDispatchedWithoutReadback(t *testing.T) {
	h, c, p, _ := fixture(t)
	write(t, filepath.Join(h.home, ".tart/no-input"), "")
	id := testclient.StartJob(t, c, validate, p)
	raw, e := testclient.Call(t, c, "job.wait", `{"job_id":"`+id+`","timeout":"8s"}`)
	var w job.Waited
	var r result
	if e != nil || json.Unmarshal(raw, &w) != nil || w.State != job.Failed || json.Unmarshal(w.Result, &r) != nil || r.Failed != "foreground_typing" || !r.Clean {
		t.Fatalf("false input verdict: %s %v", raw, e)
	}
	calls, err := os.ReadFile(filepath.Join(h.home, ".tart/calls"))
	if err != nil || strings.Count(string(calls), "peekaboo type ") != 1 {
		t.Fatalf("input repeated: %s %v", calls, err)
	}
}

func TestCleanupRefusesReplacement(t *testing.T) {
	h, c, p, _ := fixture(t)
	write(t, filepath.Join(h.home, ".tart/busy"), "")
	id := testclient.StartJob(t, c, validate, p)
	testutil.WaitFor(t, 3*time.Second, func() bool { return !absent(filepath.Join(h.home, ".tart/fake/booted")) })
	if err := os.Rename(h.workspace, h.workspace+"-moved"); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(h.workspace, "foreign")
	write(t, marker, "")
	if _, err := testclient.Call(t, c, "job.cancel", `{"job_id":"`+id+`"}`); err != nil {
		t.Fatal(err)
	}
	snap := testclient.Wait(t, c, id)
	var r result
	if snap.State != job.Canceled || absent(marker) || json.Unmarshal(snap.Result, &r) != nil || r.Clean || !strings.Contains(r.CleanupError, "Inspect ~/.tart/atelier-validation") {
		t.Fatalf("cleanup removed unowned files or claimed success: %+v", snap)
	}
}
