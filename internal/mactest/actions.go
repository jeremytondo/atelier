package mactest

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jeremytondo/atelier/internal/job"
)

type step struct {
	Op      string `json:"op" doc:"expect, click, menubar, expect_menu, menu_click, type, capture, path, path_absent, clipboard_matches or refusal. See atelier skill show mac-test."`
	Text    string `json:"text,omitempty" doc:"Exact guest UI label, nonsecret typed text, or required refusal message fragment."`
	Helper  string `json:"helper,omitempty" doc:"For path and refusal only. Basename under the verified app's Contents/Helpers."`
	Command string `json:"command,omitempty" doc:"One to three lowercase command words ending in path or list respectively."`
}

var pathQuery = regexp.MustCompile(`^([a-z][a-z-]{0,31} ){0,2}path$`)
var listQuery = regexp.MustCompile(`^([a-z][a-z-]{0,31} ){0,2}list$`)
var snapshotID = regexp.MustCompile(`^ps1_[a-f0-9]{32}$`)
var executable = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._ -]{0,127}$`)

func validSteps(steps []step) bool {
	if len(steps) == 0 || len(steps) > 24 {
		return false
	}
	captures := 0
	for _, s := range steps {
		if len(s.Text) > 160 || strings.HasPrefix(s.Text, "-") || strings.TrimSpace(s.Text) != s.Text || strings.IndexFunc(s.Text, unicode.IsControl) >= 0 {
			return false
		}
		if s.Op != "path" && s.Op != "refusal" && (s.Helper != "" || s.Command != "") {
			return false
		}
		switch s.Op {
		case "expect", "click", "menubar", "menu_click", "expect_menu", "type":
			if s.Text == "" {
				return false
			}
		case "capture", "path_absent", "clipboard_matches":
			if s.Text != "" {
				return false
			}
			if s.Op == "capture" {
				captures++
			}
		case "path":
			if !localName.MatchString(s.Helper) || !pathQuery.MatchString(s.Command) || s.Text != "" {
				return false
			}
		case "refusal":
			if !localName.MatchString(s.Helper) || !listQuery.MatchString(s.Command) || s.Text == "" {
				return false
			}
		default:
			return false
		}
	}
	return captures <= 6
}

func (w *workspace) guest(ctx context.Context, args ...string) (string, bool) {
	return w.call(ctx, append([]string{"exec", "probe"}, args...)...)
}
func (w *workspace) peek(ctx context.Context, dst any, args ...string) bool {
	return w.peekTarget(ctx, dst, nil, 0, args...)
}

type peekResponse struct {
	Success *bool
	Data    json.RawMessage
	Effect  string
	Outcome struct {
		State, Effect string
		Dispatched    *bool `json:"mutation_dispatched"`
		RetrySafe     bool  `json:"retry_safe"`
	}
	Error *struct {
		Code       string
		Dispatched bool `json:"mutation_dispatched"`
		RetrySafe  bool `json:"retry_safe"`
	}
	Target *struct {
		PID    int     `json:"pid"`
		Start  string  `json:"process_start_identity_decimal"`
		Number *uint64 `json:"process_start_identity"`
		Window *int    `json:"window_id"`
	} `json:"target_receipt"`
}

func (w *workspace) peekReply(ctx context.Context, args ...string) (peekResponse, int) {
	cmd := append([]string{"exec", "probe", "/usr/bin/env", "PEEKABOO_NO_REMOTE=1", "/opt/homebrew/bin/peekaboo"}, args...)
	out, code := w.execute(ctx, nil, append(cmd, "--no-remote", "--json")...)
	var reply peekResponse
	if json.Unmarshal([]byte(out), &reply) != nil || reply.Success == nil {
		return peekResponse{}, -1
	}
	return reply, code
}

func (r peekResponse) matches(p process, window int) bool {
	t := r.Target
	return t == nil || t.PID == p.PID && t.Start == p.Start &&
		(t.Number == nil || strconv.FormatUint(*t.Number, 10) == p.Start) &&
		(t.Window == nil || *t.Window > 0 && (window == 0 || *t.Window == window))
}

// A scoped see, window move or AXPress must attest a window. A PID-only
// see discovers its ID on the first observation.
func (r peekResponse) windowMatches(p process, window int) bool {
	return r.Target != nil && r.Target.Window != nil && r.matches(p, window)
}

func (r peekResponse) refused() bool {
	return r.Effect == "refused" || r.Outcome.State == "refused" || r.Outcome.Effect == "refused"
}

func (r peekResponse) succeeded(code int) bool {
	return code == 0 && r.Success != nil && *r.Success && r.Error == nil && !r.refused()
}

func (r peekResponse) openDispatched(code int, p process) bool {
	if r.Success == nil || r.Target == nil || !r.matches(p, 0) || r.refused() || r.Outcome.Dispatched != nil && !*r.Outcome.Dispatched {
		return false
	}
	if *r.Success {
		return r.succeeded(code)
	}
	return code == 1 && r.Error != nil && r.Error.Code == "INTERACTION_FAILED" && r.Error.Dispatched && !r.Error.RetrySafe && !r.Outcome.RetrySafe &&
		(r.Effect == "" || r.Effect == "unverifiable") && (r.Outcome.State == "" || r.Outcome.State == "indeterminate" || r.Outcome.State == "dispatched_unverified")
}

// Ordinary reads and foreground input may omit target_receipt. Check any
// supplied identity in addition to independent process and window probes.
func (w *workspace) peekTarget(ctx context.Context, dst any, expected *process, window int, args ...string) bool {
	reply, code := w.peekReply(ctx, args...)
	return reply.succeeded(code) && (expected == nil || reply.matches(*expected, window)) &&
		(dst == nil || json.Unmarshal(reply.Data, dst) == nil)
}

func (a *application) see(ctx context.Context, dst any, window int, ocr bool) int {
	args := []string{"see", "--pid", strconv.Itoa(a.PID)}
	if window != 0 {
		args = append(args, "--window-id", strconv.Itoa(window))
	}
	args = append(args, "--capture-engine", "sck")
	if ocr {
		args = append(args, "--ocr")
	}
	reply, code := a.peekReply(ctx, args...)
	if !reply.succeeded(code) || !reply.windowMatches(a.process, window) || json.Unmarshal(reply.Data, dst) != nil {
		return 0
	}
	return *reply.Target.Window
}

func (w *workspace) typeText(ctx context.Context, expected *process, text string) bool {
	// Peekaboo interprets backslash escapes as keys, even in synthOnly mode.
	args := []string{"type", strings.ReplaceAll(text, `\`, `\\`)}
	if expected != nil {
		args = append(args, "--pid", strconv.Itoa(expected.PID))
	}
	return w.peekTarget(ctx, nil, expected, 0, append(args, "--foreground", "--input-strategy", "synthOnly", "--accept-dispatched")...)
}

type process struct {
	PID    int     `json:"pid"`
	Bundle string  `json:"bundle_id"`
	Start  string  `json:"process_start_identity_decimal"`
	Number *uint64 `json:"process_start_identity"`
	Active bool    `json:"is_active"`
	Hidden bool    `json:"is_hidden"`
}
type application struct {
	*workspace
	process
	binary, path string
	menu         *menuWindow
	focused      bool
	seed         string
}

func (w *workspace) appList(ctx context.Context) []process {
	var d struct{ Apps []process }
	if !w.peek(ctx, &d, "app", "list", "--include-hidden", "--include-background") {
		return nil
	}
	for _, app := range d.Apps {
		if app.PID <= 0 || app.Bundle == "" {
			return nil
		}
	}
	return d.Apps
}

func (a *application) running(ctx context.Context, foreground bool) bool {
	var found process
	for _, app := range a.appList(ctx) {
		if app.Bundle != a.Bundle {
			continue
		}
		start, err := strconv.ParseUint(app.Start, 10, 64)
		if found.PID != 0 || app.PID <= 1 || err != nil || start == 0 || strconv.FormatUint(start, 10) != app.Start || app.Number != nil && *app.Number != start {
			return false
		}
		found = app
	}
	if found.PID == 0 || foreground && (!found.Active || found.Hidden) || a.PID != 0 && (a.PID != found.PID || a.Start != found.Start) {
		return false
	}
	cmd, ok := a.guest(ctx, "/bin/ps", "-ww", "-p", strconv.Itoa(found.PID), "-o", "comm=")
	if !ok || cmd != a.binary {
		return false
	}
	a.process = found
	return true
}

func (w *workspace) missing(ctx context.Context, path string) bool {
	out, code := w.execute(ctx, nil, "exec", "probe", "/usr/bin/stat", "-f", "%z", path)
	return code == 1 && strings.Contains(out, path+":") && strings.HasSuffix(strings.TrimSpace(out), "No such file or directory")
}

func (p *plan) test(ctx context.Context, w *workspace, r *result, j *job.Job, check func(string, func() bool) bool) bool {
	pin := r.VerifiedArtifact
	a := &application{workspace: w, process: process{Bundle: pin.BundleID}}
	dest := "/Applications/" + pin.AppName
	if !check("install_app", func() bool {
		if !w.missing(ctx, dest) {
			return false
		}
		if _, ok := w.guest(ctx, "/bin/mv", "-n", w.app, dest); !ok || !w.missing(ctx, w.app) {
			return false
		}
		w.app = dest
		exe, ok := w.guest(ctx, "/usr/bin/plutil", "-extract", "CFBundleExecutable", "raw", "-o", "-", dest+"/Contents/Info.plist")
		if !ok || !executable.MatchString(exe) {
			return false
		}
		a.binary = dest + "/Contents/MacOS/" + exe
		path, ok := w.guest(ctx, "/bin/realpath", a.binary)
		return ok && path == a.binary
	}) || !check("launch_app", func() bool { _, ok := w.guest(ctx, "/usr/bin/open", "-n", dest); return ok }) ||
		!check("running_build", func() bool {
			return poll(ctx, 20*time.Second, func(ctx context.Context) bool { return a.running(ctx, false) })
		}) {
		return false
	}
	r.Session.Ready = true
	if !check("initial_capture", func() bool { return p.capture(ctx, w, r.Session) }) {
		return false
	}
	for i, s := range p.steps {
		if j.Checkpoint(*r) != nil {
			r.Failed = "checkpoint"
			return false
		}
		ok := check(fmt.Sprintf("step_%02d_%s", i+1, s.Op), func() bool {
			if !a.running(ctx, s.Op == "type") {
				return false
			}
			if s.Op == "capture" {
				return (a.menu == nil || a.sameMenu(ctx)) && p.capture(ctx, w, r.Session) &&
					a.running(ctx, false) && (a.menu == nil || a.sameMenu(ctx))
			}
			return a.do(ctx, s)
		})
		r.Session.Steps = append(r.Session.Steps, outcome{Step: i + 1, Op: s.Op, Passed: ok})
		if !ok {
			return false
		}
	}
	return check("still_running", func() bool { return a.running(ctx, false) })
}

func (a *application) do(ctx context.Context, s step) bool {
	switch s.Op {
	case "path", "refusal":
		return a.query(ctx, s)
	case "path_absent":
		return a.path != "" && a.missing(ctx, a.path) && a.missing(ctx, filepath.Dir(a.path))
	case "clipboard_matches":
		if a.seed == "" || a.menu != nil {
			return false
		}
		a.seed = ""
		return a.path != "" && poll(ctx, 4*time.Second, func(ctx context.Context) bool {
			value, code := a.execute(ctx, nil, "exec", "probe", "/usr/bin/pbpaste")
			return code == 0 && value == a.path
		})
	case "type":
		return a.menu == nil && a.typeText(ctx, &a.process, s.Text) && a.running(ctx, false)
	case "menubar":
		return a.openMenu(ctx, s.Text)
	case "expect_menu", "menu_click":
		return a.menuItem(ctx, s)
	}
	if a.menu != nil {
		return false
	}
	window := a.visibleWindow(ctx)
	if window == 0 {
		return false
	}
	var el element
	var snap string
	if !poll(ctx, 8*time.Second, func(ctx context.Context) bool {
		var d struct {
			Snapshot string    `json:"snapshot_id"`
			Elements []element `json:"ui_elements"`
		}
		if a.see(ctx, &d, window, false) == 0 {
			return false
		}
		n := 0
		for _, e := range d.Elements {
			if e.Label == s.Text || e.Title == s.Text || e.Value == s.Text || e.Description == s.Text {
				el = e
				n++
			}
		}
		snap = d.Snapshot
		return n == 1
	}) {
		return false
	}
	if !a.running(ctx, true) {
		return false
	}
	if s.Op == "expect" {
		return true
	}
	if !snapshotID.MatchString(snap) || !localName.MatchString(el.ID) || !a.seedClipboard(ctx) {
		return false
	}
	reply, code := a.peekReply(ctx, "action", "AXPress", "--on", el.ID, "--snapshot", snap, "--foreground")
	return reply.succeeded(code) && reply.windowMatches(a.process, window)
}

func (a *application) seedClipboard(ctx context.Context) bool {
	if a.path == "" {
		return true
	}
	a.seed = rand.Text()
	if _, code := a.execute(ctx, []byte(a.seed), "exec", "-i", "probe", "/usr/bin/pbcopy"); code != 0 {
		return false
	}
	return a.seedIntact(ctx)
}

func (a *application) seedIntact(ctx context.Context) bool {
	value, code := a.execute(ctx, nil, "exec", "probe", "/usr/bin/pbpaste")
	return code == 0 && value == a.seed
}

type element struct {
	ID, Label, Title, Value, Description string
	Bounds                               struct{ X, Y, Width, Height float64 }
}

func (a *application) query(ctx context.Context, s step) bool {
	helper := a.app + "/Contents/Helpers/" + s.Helper
	if path, ok := a.guest(ctx, "/bin/realpath", helper); !ok || path != helper {
		return false
	}
	args := append([]string{"exec", "probe", helper}, strings.Fields(s.Command)...)
	if s.Op == "refusal" {
		out, code := a.execute(ctx, nil, append(args, "--json")...)
		var reply struct {
			Error struct {
				Message string
				Data    struct{ Code string }
			}
		}
		return code != 0 && code != -1 && json.Unmarshal([]byte(out), &reply) == nil && reply.Error.Data.Code == "refused" && strings.Contains(reply.Error.Message, s.Text)
	}
	// Registration may lag first launch. Poll only this read-only lookup.
	return poll(ctx, 15*time.Second, func(ctx context.Context) bool {
		raw, code := a.execute(ctx, nil, args...)
		path := strings.TrimSuffix(raw, "\n")
		if code != 0 || len(path) > 1024 || !strings.HasPrefix(path, "/Users/") || filepath.Clean(path) != path || strings.IndexFunc(path, unicode.IsControl) >= 0 {
			return false
		}
		a.seed = ""
		a.path = path
		return true
	})
}

type appWindow struct {
	ID      int  `json:"window_id"`
	Layer   int  `json:"layer"`
	Visible bool `json:"is_on_screen"`
	Key     bool `json:"is_key"`
	Bounds  struct{ X, Y, Width, Height int }
}

// Only operate on a unique normal window of this process. If an app
// opens behind the Dock, move the same window once and observe it again.
func (a *application) visibleWindow(ctx context.Context) int {
	pid := strconv.Itoa(a.PID)
	find := func(ctx context.Context) (appWindow, bool) {
		var d struct {
			App     process `json:"target_application_info"`
			Windows []appWindow
		}
		if !a.peekTarget(ctx, &d, &a.process, 0, "window", "list", "--pid", pid) || d.App.PID != a.PID || d.App.Bundle != a.Bundle || d.App.Start != "" && d.App.Start != a.Start {
			return appWindow{}, false
		}
		var found appWindow
		count := 0
		for _, win := range d.Windows {
			if win.ID <= 0 || win.Layer != 0 || !win.Visible {
				continue
			}
			if found.Key && win.Key {
				return appWindow{}, false
			}
			if !found.Key {
				found = win
			}
			count++
		}
		return found, count == 1 || found.Key
	}
	var w appWindow
	if !poll(ctx, 5*time.Second, func(ctx context.Context) bool { var ok bool; w, ok = find(ctx); return ok }) {
		return 0
	}
	if !a.running(ctx, false) {
		return 0
	}
	if !w.safe() {
		b := w.Bounds
		if b.Width <= 0 || b.Height <= 0 || b.Width > 1440 || b.Height > 770 {
			return 0
		}
		x := min(340, (1440-b.Width)/2)
		reply, code := a.peekReply(ctx, "window", "move", "--pid", pid, "--window-id", strconv.Itoa(w.ID), "--x", strconv.Itoa(x), "--y", "40")
		if !reply.succeeded(code) || !reply.windowMatches(a.process, w.ID) {
			return 0
		}
	}
	if !a.running(ctx, false) {
		return 0
	}
	if !a.Active {
		var target process
		if a.focused || !a.peekTarget(ctx, &target, &a.process, 0, "app", "focus", "--pid", pid, "--foreground") || target.Bundle != a.Bundle {
			return 0
		}
		a.focused = true
	}
	if !poll(ctx, 4*time.Second, func(ctx context.Context) bool {
		moved, ok := find(ctx)
		return ok && moved.ID == w.ID && moved.safe() && a.running(ctx, true)
	}) {
		return 0
	}
	return w.ID
}

func (w appWindow) safe() bool {
	b := w.Bounds
	return b.Width > 0 && b.Height > 0 && b.X >= 0 && b.Y >= 30 && b.X <= 1440-b.Width && b.Y <= 810-b.Height
}
