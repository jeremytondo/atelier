package mactest

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testclient"
)

const fakeActions = `
 "exec probe /usr/local/libexec/atelier-test-accessibility /Applications/Demo App.app 123 "*)
  test -e launched
  test "$6" = "$(cat ../expected-build)"
  pause grant
  if [ -e ../denied-grant ] || [ -e ../denied-replaced ]; then touch refusal; echo accessibility-denied; exit 77; fi
  if [ -e ../grant-prompt ]; then exec /bin/sleep 45; fi
  if [ -e ../no-grant ]; then echo sensitive-error; exit 1; fi
  if [ -e ../wrong-grant ]; then echo agent-ok; exit 0; fi
  echo accessibility-ok ;;
 "exec probe /usr/local/libexec/atelier-test-screen-recording /Applications/Demo App.app 123 "*)
  test -e launched
  test "$6" = "$(cat ../expected-build)"
  echo screen-recording-ok ;;
 "exec probe /usr/local/libexec/atelier-test-microphone /Applications/Demo App.app 123 "*)
  test -e launched
  test "$6" = "$(cat ../expected-build)"
  if [ -e ../denied-mic ]; then echo microphone-denied; exit 77; fi
  if [ -e ../missing-mic ]; then exit 127; fi
  if [ -e ../wrong-mic ]; then echo accessibility-ok; exit 0; fi
  echo microphone-ok ;;
 "exec probe /usr/bin/stat -f %z /private/tmp/atelier-"*".png") wc -c < screen ;;
 "exec probe /usr/bin/shasum -a 256 /private/tmp/atelier-"*".png") printf '%s  %s\n' "$(cat sum)" "$6" ;;
 "exec probe /bin/dd if=/private/tmp/atelier-"*".png bs=1048576 skip=0 count=1")
  test ! -e ../bad-capture
  cat screen ;;
 "exec probe /usr/bin/stat -f %z "*)
  if [ -e ../retained ] && [ "${6%/*}" = /private/tmp ]; then echo 4096; exit 0; fi
  echo "stat: $6: stat: No such file or directory" >&2
  exit 1 ;;
 "exec probe /bin/mv -n "*" /Applications/Demo App.app") test "$5" = "$(cat guest-dir)/unpacked/Demo App.app" ;;
 "exec probe /usr/bin/plutil -extract CFBundleExecutable raw -o - /Applications/Demo App.app/Contents/Info.plist") echo Demo ;;
 "exec probe /bin/realpath /Applications/Demo App.app/"*) echo "$4" ;;
 "exec probe /usr/bin/open -n /Applications/Demo App.app") test -e exit-verified; touch launched ;;
 "exec probe /bin/ps -ww -p 123 -o comm=") echo '/Applications/Demo App.app/Contents/MacOS/Demo' ;;
 "exec probe /usr/bin/env PEEKABOO_NO_REMOTE=1 /opt/homebrew/bin/peekaboo see --mode screen --screen-index 0 --capture-engine sck --format png --path /private/tmp/atelier-"*".png --no-elements --no-remote --json")
  pause export
  touch initial-capture
  echo '{"success":true}' ;;
 "exec -i probe /bin/bash -c "*)
   test "$#" = 10 && test "$7" = atelier
   test -e launched
   printf x >> dispatched
   pause command
   if [ -e ../lost-command ]; then cat >/dev/null; printf '0 2 0\nx'; exit 0; fi
   if [ -e ../failed-transport ]; then exit 7; fi
   if [ -e ../short-input ]; then cat >/dev/null; exec </dev/null; fi
   export TMPDIR="$PWD"
   exec /bin/bash -c 'if ! command -v shasum >/dev/null; then shasum() { sha256sum; }; fi
'"$6" "$7" "$8" "$9" "${10}" ;;
`

func appFixture(t *testing.T) (*pullTest, runParams) {
	t.Helper()
	f := sessionFixture(t)
	return f, prepareFakeApp(t, f)
}

// Generate the immutable fake screen once. Each actual capture still
// transfers, verifies and re-encodes the guest PNG.
var fakeScreen = sync.OnceValues(func() (string, error) {
	var screen bytes.Buffer
	err := png.Encode(&screen, image.NewRGBA(image.Rect(0, 0, 1440, 900)))
	return screen.String(), err
})

func prepareFakeApp(t *testing.T, f *pullTest) runParams {
	t.Helper()
	screen, err := fakeScreen()
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(f.root, "fake/screen"), screen)
	write(t, filepath.Join(f.root, "fake/sum"), fmt.Sprintf("%x", sha256.Sum256([]byte(screen))))
	return runParams{HostID: f.id, Image: f.image, Artifact: demo("signed")}
}

// One bounded wait includes guest readback, multiple 1440x900 PNGs under
// -race and teardown. A slow capture must never trigger another start.
func (f *pullTest) waitSession(t *testing.T, id string) (job.Snapshot, result) {
	t.Helper()
	return f.checkedResult(t, testclient.WaitFor(t, f.c, id, 30*time.Second))
}

func TestAppSession(t *testing.T) {
	for _, tc := range []struct{ flag, fail string }{
		{"", ""},
		{"stale-pid", "textedit_exit"},
		{"bad-capture", "initial_capture"},
		{"replaced-process", "initial_capture"},
		{"stapled-rejected", "gatekeeper_execute"},
		{"fail-run", "guest_agent_aqua"},
	} {
		t.Run("app-"+tc.flag, func(t *testing.T) {
			f, p := appFixture(t)
			if tc.flag != "" {
				write(t, filepath.Join(f.root, tc.flag), "")
			}
			id := testclient.StartJob(t, f.c, run, encode(p))
			if tc.fail == "" {
				f.stopReady(t, id)
			}
			snap, r := f.waitSession(t, id)
			f.checkExport(t, snap)
			if r.Failed != tc.fail || r.Session == nil || !r.Clean || !absent(f.workspace) || ((tc.fail == "") != (snap.State == job.Succeeded)) {
				log, _ := os.ReadFile(filepath.Join(f.root, "calls"))
				t.Fatalf("%s %v: %s", r.Failed, snap.Error, log[max(0, len(log)-480):])
			}
			log := checkNoReplay(t, f.root)
			if tc.flag == "stale-pid" && (!strings.Contains(log, "app quit") || strings.Contains(log, "open -n /Applications")) {
				t.Fatal("launched without confirming editor exit")
			}
			if tc.fail != "" {
				f.noScreenshots(t, snap, r)
				return
			}
			dir := filepath.Join(f.home, "atelier-mac-test/evidence", id)
			if r.Session.Ready || r.Session.Last.Outcome != "stopping" || len(r.Session.Screenshots) != 1 || r.Session.Log != "checks.json" {
				t.Fatal(string(snap.Result))
			}
			for _, name := range append(r.Session.Screenshots, "checks.json", "result.json") {
				data, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil {
					t.Fatal(err)
				}
				if strings.HasSuffix(name, ".png") {
					if _, err := png.Decode(bytes.NewReader(data)); err != nil {
						t.Fatal(err)
					}
				} else if !json.Valid(data) || strings.Contains(string(data), "nonsecret") || strings.Contains(string(data), "/Users/") {
					t.Fatal("unsanitized evidence")
				}
			}
		})
	}
}

func TestSessionAdmission(t *testing.T) {
	f, p := appFixture(t)
	if _, err := testclient.Call(t, f.c, legacyRun, encode(p)); err == nil || err.Data.Code != rpc.CodeNotFound {
		t.Fatal("legacy runner is still callable")
	}
	for _, change := range []func(*runParams){
		func(p *runParams) { p.HostID = "other" },
		func(p *runParams) { p.Image = imagePrefix + strings.Repeat("f", 64) },
		func(p *runParams) { p.TimeoutSeconds = 601 },
	} {
		q := p
		change(&q)
		if _, err := testclient.Call(t, f.c, run, encode(q)); err == nil {
			t.Fatal("admitted unsafe session")
		}
	}
	if _, err := f.reg.Call(t.Context(), run, json.RawMessage(encode(p))); err == nil {
		t.Fatal("unbound caller")
	}
	if !absent(filepath.Join(f.root, "calls")) {
		t.Fatal("mutated before admission")
	}
	write(t, filepath.Join(f.dest, "disk.img"), "corrupt!")
	snap, r := f.wait(t, testclient.StartJob(t, f.c, run, encode(p)))
	f.checkExport(t, snap)
	if !r.Clean || snap.State != job.Failed || r.Failed != "offline_image" || !absent(f.workspace) {
		t.Fatal(string(snap.Result))
	}
}

func TestSessionCancelOrExpire(t *testing.T) {
	for _, expire := range []bool{false, true} {
		f, p := appFixture(t)
		if expire {
			p.TimeoutSeconds = 1
		}
		write(t, filepath.Join(f.root, "pause-aqua"), "")
		// Discard acceptance. Reconcile with the same server's visible job list.
		if _, err := testclient.Call(t, f.c, run, encode(p)); err != nil {
			t.Fatal(err)
		}
		testutil.WaitFor(t, 2*time.Second, func() bool { return !absent(filepath.Join(f.root, "paused")) })
		raw, err := testclient.Call(t, f.c, "job.list", "{}")
		var list job.List
		if err != nil || json.Unmarshal(raw, &list) != nil || len(list.Jobs) != 1 {
			t.Fatal(string(raw))
		}
		id := list.Jobs[0].JobID
		if _, err := testclient.Call(t, f.c, run, encode(p)); err == nil || err.Data.Code != rpc.CodeUnavailable {
			t.Fatal("second admission")
		}
		if _, err := testclient.Call(t, f.c, validate, f.request); err == nil || err.Data.Code != rpc.CodeUnavailable {
			t.Fatal("concurrent validation")
		}
		if !expire {
			if _, err := testclient.Call(t, f.c, "job.cancel", encode(job.CancelParams{JobID: id})); err != nil {
				t.Fatal(err)
			}
		}
		snap, r := f.wait(t, id)
		f.checkExport(t, snap)
		if !r.Clean || !absent(f.workspace) || r.Session.Expired != expire || !expire && snap.State != job.Canceled || expire && snap.State != job.Failed {
			t.Fatal(string(snap.Result))
		}
	}
}

func (f *pullTest) checkExport(t *testing.T, s job.Snapshot) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.home, "atelier-mac-test/evidence", s.JobID, "result.json"))
	if err != nil {
		t.Fatal(err)
	}
	testutil.SameJSON(t, "exported result", data, string(s.Result))
}

func TestSessionFailureBeforeExpiry(t *testing.T) {
	f, p := appFixture(t)
	p.TimeoutSeconds = 2
	write(t, filepath.Join(f.root, "denied"), "")
	write(t, filepath.Join(f.root, "pause-export"), "")
	snap, r := f.wait(t, testclient.StartJob(t, f.c, run, encode(p)))
	f.checkExport(t, snap)
	if !absent(filepath.Join(f.root, "paused")) || len(r.Session.Screenshots) != 0 || snap.State != job.Failed || !r.Clean || r.Session.Expired ||
		r.Failed != "peekaboo_permissions" || snap.Error == nil || !strings.Contains(snap.Error.Message, r.Failed) {
		t.Fatalf("failed check lost during export: %s %v", snap.Result, snap.Error)
	}
}

func TestExpiredCleanupFailure(t *testing.T) {
	f, p := appFixture(t)
	p.TimeoutSeconds = 1
	write(t, filepath.Join(f.root, "pause-aqua"), "")
	id := testclient.StartJob(t, f.c, run, encode(p))
	testutil.WaitFor(t, 2*time.Second, func() bool { return !absent(filepath.Join(f.root, "paused")) })
	foreign := filepath.Join(f.workspace, "vms/probe/unknown")
	write(t, foreign, "preserve")
	snap, r := f.wait(t, id)
	f.checkExport(t, snap)
	if snap.State != job.Failed || !r.Session.Expired || r.Clean || r.CleanupError == "" || snap.Error.Message != r.CleanupError || absent(foreign) {
		t.Fatalf("%s %v", snap.Result, snap.Error)
	}
}

func checkNoReplay(t *testing.T, root string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, "calls"))
	if err != nil {
		t.Fatal(err)
	}
	log := string(data)
	for _, action := range []string{"open -a TextEdit", "app quit", "--pid 42 --foreground", "open -n /Applications"} {
		if strings.Count(log, action) > 1 {
			t.Fatalf("replayed %s", action)
		}
	}
	return log
}

func TestEditorGuards(t *testing.T) {
	for _, tc := range []struct{ flag, fail string }{
		{"prior-editor", "textedit_absent_before_open"},
		{"empty-inventory", "textedit_absent_before_open"},
		{"new-editor", "textedit_identity_before_quit"},
		{"type-refused", "foreground_typing"},
		{"wrong-type-window", "foreground_typing"},
		{"type-conflict", "foreground_typing"},
		{"wrong-quit", "quit_textedit"},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			h, c, p, _ := fixture(t)
			root := filepath.Dir(h.workspace)
			write(t, filepath.Join(root, tc.flag), "")
			snap := testclient.Wait(t, c, testclient.StartJob(t, c, validate, p))
			var r result
			if snap.State != job.Failed || json.Unmarshal(snap.Result, &r) != nil || !r.Clean || r.Failed != tc.fail || !absent(h.workspace) {
				t.Fatal(string(snap.Result))
			}
			log := checkNoReplay(t, root)
			checkNoAppInstallOrLaunch(t, log)
			if strings.Contains(log, "app quit") != (tc.flag == "wrong-quit") || strings.Contains(log, "open -a TextEdit") != (tc.fail != "textedit_absent_before_open") {
				t.Fatal("unsafe editor launch or quit")
			}
		})
	}
}
