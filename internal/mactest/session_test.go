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
 "exec probe /usr/bin/stat -f %z /private/tmp/atelier-"*".png") wc -c < screen ;;
 "exec probe /usr/bin/shasum -a 256 /private/tmp/atelier-"*".png") printf '%s  %s\n' "$(cat sum)" "$6" ;;
 "exec probe /bin/dd if=/private/tmp/atelier-"*".png bs=1048576 skip=0 count=1")
  test ! -e ../bad-capture
  cat screen ;;
 "exec probe /usr/bin/stat -f %z "*)
  echo "stat: $6: stat: No such file or directory" >&2
  exit 1 ;;
 "exec probe /bin/mv -n "*" /Applications/Demo App.app") test "$5" = "$(cat guest-dir)/unpacked/Demo App.app" ;;
 "exec probe /usr/bin/plutil -extract CFBundleExecutable raw -o - /Applications/Demo App.app/Contents/Info.plist") echo Demo ;;
 "exec probe /bin/realpath /Applications/Demo App.app/"*) echo "$4" ;;
 "exec probe /usr/bin/open -n /Applications/Demo App.app") test -e exit-verified; touch launched ;;
 "exec probe /bin/ps -ww -p 123 -o comm=") echo '/Applications/Demo App.app/Contents/MacOS/Demo' ;;
 "exec probe /Applications/Demo App.app/Contents/Helpers/demo mac config path") echo /Users/test/.config/demo/file ;;
 "exec probe /Applications/Demo App.app/Contents/Helpers/demo mac window list --json")
  echo '{"error":{"data":{"code":"refused"},"message":"needs Accessibility permission"}}' >&2
  exit 5 ;;
 "exec -i probe /usr/bin/pbcopy") cat > clipboard ;;
 "exec probe /usr/bin/pbpaste") cat clipboard ;;
 "exec probe /usr/bin/env PEEKABOO_NO_REMOTE=1 /opt/homebrew/bin/peekaboo see --mode screen --screen-index 0 --capture-engine sck --format png --path /private/tmp/atelier-"*".png --no-elements --no-remote --json")
  pause export
  echo '{"success":true}' ;;
 "exec probe /usr/bin/env PEEKABOO_NO_REMOTE=1 /opt/homebrew/bin/peekaboo type "*" --pid 123 --foreground --input-strategy synthOnly --accept-dispatched --no-remote --json")
  test ! -e menu
  test "$7" = 'nonsecret\\n\\t\\b\\e\\\\'
  echo '{"success":true,"outcome":{"state":"dispatched_unverified"}}' ;;
 "exec probe /usr/bin/env PEEKABOO_NO_REMOTE=1 /opt/homebrew/bin/peekaboo window list --pid 123 --no-remote --json")
  x=719; y=220; h=689
  if [ -e focused ]; then h=673; fi
  if [ -e moved ]; then x=340; y=40; fi
  printf '{"success":true,"data":{"target_application_info":{"pid":123,"bundle_id":"com.example.Demo"},"windows":[{"window_id":12,"layer":0,"is_on_screen":true,"bounds":{"x":%s,"y":%s,"width":460,"height":%s}}]}}\n' "$x" "$y" "$h" ;;
 "exec probe /usr/bin/env PEEKABOO_NO_REMOTE=1 /opt/homebrew/bin/peekaboo window move --pid 123 --window-id 12 --x 340 --y 40 --no-remote --json")
  test ! -e moved
  touch moved
  test ! -e ../lost-move
  win=12
  if [ -e ../wrong-move ]; then win=13; fi
  printf '{"success":true,"target_receipt":{"pid":123,"window_id":%s,"process_start_identity_decimal":"100"}}\n' "$win" ;;
 "exec probe /usr/bin/env PEEKABOO_NO_REMOTE=1 /opt/homebrew/bin/peekaboo app focus --pid 123 --foreground --no-remote --json")
  test -e moved
  test ! -e focused
  touch focused
  echo '{"success":true,"data":{"action":"focus","bundle_id":"com.example.Demo"}}' ;;
 "exec probe /usr/bin/env PEEKABOO_NO_REMOTE=1 /opt/homebrew/bin/peekaboo see --pid 123 --window-id 12 --capture-engine sck --no-remote --json")
  test -e moved
  test -e focused
  touch seen
  echo '{"success":true,"target_receipt":{"pid":123,"window_id":12,"process_start_identity_decimal":"100"},"data":{"snapshot_id":"ps1_11223344556677889900aabbccddeeff","ui_elements":[{"id":"elem_1","label":"Copy"}]}}' ;;
 "exec probe /usr/bin/osascript -l JavaScript -e "*" 123")
  test "$#" = 8
  case "$7" in *'$.CGWindowListCopyWindowInfo(1, 0)'*) ;; *) exit 2;; esac
  items='{"owner":123,"n":45,"layer":0}'
  if [ -e menu ] && [ ! -e opening ]; then
    touch opening
    if [ -e ../invalid-probe ]; then echo '{"ok":false}'; exit 0; fi
  elif [ -e menu ]; then
    x=1065; clear=true
    if [ -e ocr ] && [ -e ../covered ]; then clear=false; fi
    if [ -e ocr ] && [ -e ../moved-menu ]; then x=1064; fi
    m=$(printf '{"n":57,"layer":101,"x":%s,"y":31,"w":369,"h":326,"alpha":1,"onscreen":true,"owner":123,"clear":%s}' "$x" "$clear")
    items="$items,$m"
    if [ -e ../two-menus ]; then items="$items,"'{"n":58,"owner":123,"layer":101,"x":850,"y":31,"w":180,"h":210,"alpha":1,"onscreen":true,"clear":true}'; fi
  fi
  printf '{"ok":true,"total":20,"windows":[%s]}\n' "$items" ;;
 "exec probe /usr/bin/env PEEKABOO_NO_REMOTE=1 /opt/homebrew/bin/peekaboo menubar click Demo --pid 123 --foreground --no-remote --json")
  test ! -e menu
  if [ -e first-seed ]; then test "$(cat clipboard)" != /Users/test/.config/demo/file; fi
  touch menu
  test ! -e ../lost-open
  if [ -e ../menu-refused ]; then
    echo '{"success":false,"target_receipt":{"pid":123,"process_start_identity_decimal":"100"},"effect":"refused","error":{"code":"INTERACTION_FAILED","mutation_dispatched":false}}'
  else
    start=100
    if [ -e ../wrong-menubar ]; then start=101; fi
    printf '{"success":false,"target_receipt":{"pid":123,"process_start_identity_decimal":"%s"},"effect":"unverifiable","outcome":{"state":"indeterminate"},"error":{"code":"INTERACTION_FAILED","mutation_dispatched":true,"retry_safe":false}}\n' "$start"
  fi
  exit 1 ;;
 "exec probe /usr/bin/env PEEKABOO_NO_REMOTE=1 /opt/homebrew/bin/peekaboo see --pid 123 --window-id 57 --capture-engine sck --ocr --no-remote --json")
  test -e menu
  touch ocr
  win=57
  if [ -e ../wrong-ocr ]; then win=58; fi
  item='{"label":"Copy","description":"ocr","bounds":{"x":1081.95,"y":157,"width":146.6,"height":12}}'
  if [ -e ../duplicate-item ]; then item="$item,$item"; fi
  if [ -e ../outside ]; then item='{"label":"Copy","description":"ocr","bounds":{"x":995,"y":157,"width":146.6,"height":12}}'; fi
  if [ -e ../ax-only ]; then item='{"label":"Copy now","description":"ocr"}'; fi
  printf '{"success":true,"target_receipt":{"pid":123,"window_id":%s,"process_start_identity_decimal":"100"},"data":{"ui_elements":[{"label":"Copy","description":"AXButton"},%s]}}\n' "$win" "$item" ;;
 "exec probe /usr/bin/env PEEKABOO_NO_REMOTE=1 /opt/homebrew/bin/peekaboo action AXPress --on elem_1 --snapshot ps1_11223344556677889900aabbccddeeff --foreground --no-remote --json")
  test -e seen && test -e moved && test -e exit-verified
  test -s clipboard
  cp clipboard first-seed
  if [ ! -e ../no-write ];then printf /Users/test/.config/demo/file > clipboard;fi
  test ! -e ../lose-click
  if [ -e ../missing-press-receipt ]; then
    echo '{"success":true}'
  else
    echo '{"success":true,"target_receipt":{"pid":123,"process_start_identity_decimal":"100","process_start_identity":100,"window_id":12}}'
  fi ;;
 "exec probe /usr/bin/env PEEKABOO_NO_REMOTE=1 /opt/homebrew/bin/peekaboo click --at 1155,163 --global --foreground --no-remote --json")
  test -e menu
  if [ ! -e ../stuck-menu ]; then rm menu; fi
  test -s clipboard
  test "$(cat clipboard)" != "$(cat first-seed)"
  test "$(cat clipboard)" != /Users/test/.config/demo/file
  if [ ! -e ../no-menu-write ];then printf /Users/test/.config/demo/file > clipboard;fi
  test ! -e ../lost-menu-click
  echo '{"success":true,"effect":"unverifiable","outcome":{"state":"dispatched_unverified"}}' ;;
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
	return runParams{HostID: f.id, Image: f.image, Artifact: demo("signed"), Steps: []step{
		{Op: "path", Helper: "demo", Command: "mac config path"}, {Op: "path_absent"}, {Op: "expect", Text: "Copy"}, {Op: "capture"}, {Op: "click", Text: "Copy"}, {Op: "clipboard_matches"}, {Op: "path_absent"},
		{Op: "menubar", Text: "Demo"}, {Op: "expect_menu", Text: "Copy"}, {Op: "capture"}, {Op: "menu_click", Text: "Copy"}, {Op: "clipboard_matches"}, {Op: "path_absent"},
		{Op: "refusal", Helper: "demo", Command: "mac window list", Text: "Accessibility"}, {Op: "type", Text: "nonsecret\\n\\t\\b\\e\\\\"},
	}}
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
		{"lose-click", "step_05_click"},
		{"bad-capture", "initial_capture"},
		{"stapled-rejected", "gatekeeper_execute"},
		{"fail-run", "guest_agent_aqua"},
	} {
		t.Run("app-"+tc.flag, func(t *testing.T) {
			f, p := appFixture(t)
			if tc.flag != "" {
				write(t, filepath.Join(f.root, tc.flag), "")
			}
			id := testclient.StartJob(t, f.c, run, encode(p))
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
			if tc.flag == "lose-click" && (!strings.Contains(log, "action AXPress") || len(r.Session.Screenshots) != 3 || len(r.Session.Steps) != 5 || r.Session.Steps[4].Passed || r.Session.Log != "checks.json") {
				t.Fatal("missing failed action evidence")
			}
			if tc.fail != "" {
				return
			}
			dir := filepath.Join(f.home, "atelier-mac-test/evidence", id)
			if !r.Session.Ready || len(r.Session.Steps) != len(p.Steps) || len(r.Session.Screenshots) != 4 || r.Session.Log != "checks.json" {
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
	for _, change := range []func(*runParams){
		func(p *runParams) { p.HostID = "other" }, func(p *runParams) { p.Image = imagePrefix + strings.Repeat("f", 64) }, func(p *runParams) { p.Steps = []step{{Op: "shell"}} }, func(p *runParams) { p.Steps = []step{{Op: "path", Helper: "../bin", Command: "path"}} }, func(p *runParams) { p.Steps = []step{{Op: "path", Helper: "tool", Command: "--exec path"}} }, func(p *runParams) { p.Steps = []step{{Op: "type", Text: "--help"}} },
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
	if absent(filepath.Join(f.root, "paused")) || snap.State != job.Failed || !r.Clean || r.Session.Expired ||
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
	for _, action := range []string{"open -a TextEdit", "app quit", "--pid 42 --foreground", "open -n /Applications", "action AXPress", "window move", "app focus", "menubar click", "click --at"} {
		if strings.Count(log, action) > 1 {
			t.Fatalf("replayed %s", action)
		}
	}
	if strings.Contains(log, "click --on") || strings.Contains(log, "--snapshot ps1_11223344556677889900aabbccddeeff --pid") {
		t.Fatal("action replay")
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

// Start at the verified launch boundary. Exercise the actual guest commands
// and ownership checks without a server, boot, install or evidence export.
func actionFixture(t *testing.T, flag string) (*application, string) {
	t.Helper()
	home := t.TempDir()
	root := filepath.Join(home, ".tart")
	h := &host{home: home, tart: filepath.Join(home, "tart"), workspace: filepath.Join(root, "atelier-validation"), cloneFile: fakeClone}
	setupFakeTart(t, h)
	write(t, filepath.Join(root, flag), "")
	for _, marker := range []string{"launched", "exit-verified"} {
		write(t, filepath.Join(root, "fake", marker), "")
	}
	w := cloneFixture(t, h, func() {})
	t.Cleanup(func() {
		defer w.base.close()
		if !w.cleanup() || !absent(h.workspace) {
			t.Error("guest cleanup failed")
		}
	})
	w.app = "/Applications/Demo App.app"
	a := &application{workspace: w, process: process{Bundle: "com.example.Demo"}, binary: w.app + "/Contents/MacOS/Demo"}
	if !a.running(t.Context(), false) {
		t.Fatal("missing app")
	}
	return a, root
}

func TestActionGuards(t *testing.T) {
	for _, tc := range []struct{ flag, fail string }{
		{"wrong-move", "expect"}, {"lost-move", "expect"}, {"replaced-process", "expect"},
		{"missing-press-receipt", "click"}, {"no-write", "first readback"},
		{"lost-menu-click", "menu_click"}, {"stuck-menu", "menu_click"}, {"no-menu-write", "second readback"},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			t.Parallel()
			a, root := actionFixture(t, tc.flag)
			for _, op := range []struct {
				name string
				step step
			}{
				{"path", step{Op: "path", Helper: "demo", Command: "mac config path"}},
				{"expect", step{Op: "expect", Text: "Copy"}},
				{"click", step{Op: "click", Text: "Copy"}},
				{"first readback", step{Op: "clipboard_matches"}},
				{"menubar", step{Op: "menubar", Text: "Demo"}},
				{"menu_click", step{Op: "menu_click", Text: "Copy"}},
				{"second readback", step{Op: "clipboard_matches"}},
			} {
				if !a.do(t.Context(), op.step) {
					if op.name != tc.fail {
						t.Fatalf("failed at %s, want %s", op.name, tc.fail)
					}
					log := checkNoReplay(t, root)
					if op.name == "menu_click" && (!strings.Contains(log, "click --at") || a.menu == nil) {
						t.Fatal("uncertain click marked dismissed")
					}
					if op.step.Op == "clipboard_matches" && (a.seed != "" || a.menu != nil || a.do(t.Context(), op.step)) {
						t.Fatal("reused a clipboard challenge or left menu open")
					}
					return
				}
			}
			t.Fatal("accepted unsafe action")
		})
	}
}

func TestMenuGuards(t *testing.T) {
	for _, flag := range []string{"lost-open", "menu-refused", "wrong-menubar", "invalid-probe", "two-menus", "wrong-ocr", "covered", "moved-menu", "menu-process", "duplicate-item", "outside", "ax-only", "typing"} {
		t.Run(flag, func(t *testing.T) {
			t.Parallel()
			a, root := actionFixture(t, flag)
			wantOpen := flag != "lost-open" && flag != "menu-refused" && flag != "wrong-menubar" && flag != "invalid-probe" && flag != "two-menus"
			if a.do(t.Context(), step{Op: "menubar", Text: "Demo"}) != wantOpen {
				t.Fatal("unexpected menu state")
			}
			next := step{Op: "menu_click", Text: "Copy"}
			if flag == "typing" {
				next = step{Op: "type", Text: "must-not-type"}
			}
			if wantOpen && a.do(t.Context(), next) {
				t.Fatal("accepted unsafe action")
			}
			log := checkNoReplay(t, root)
			if strings.Count(log, "menubar click") != 1 || strings.Contains(log, "click --at") || strings.Contains(log, "must-not-type") {
				t.Fatal("unsafe dispatch")
			}
		})
	}
}
