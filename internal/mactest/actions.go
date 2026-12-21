package mactest

import (
	"context"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var executable = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._ -]{0,127}$`)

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
	}
	Error  *struct{}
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

func (r peekResponse) refused() bool {
	return r.Effect == "refused" || r.Outcome.State == "refused" || r.Outcome.Effect == "refused"
}

func (r peekResponse) succeeded(code int) bool {
	return code == 0 && r.Success != nil && *r.Success && r.Error == nil && !r.refused()
}

// Ordinary reads and foreground input may omit target_receipt. Check any
// supplied identity in addition to independent process and window probes.
func (w *workspace) peekTarget(ctx context.Context, dst any, expected *process, window int, args ...string) bool {
	reply, code := w.peekReply(ctx, args...)
	return reply.succeeded(code) && (expected == nil || reply.matches(*expected, window)) &&
		(dst == nil || json.Unmarshal(reply.Data, dst) == nil)
}

func (a *application) see(ctx context.Context, dst any) int {
	reply, code := a.peekReply(ctx, "see", "--pid", strconv.Itoa(a.PID), "--capture-engine", "sck")
	if !reply.succeeded(code) || reply.Target == nil || reply.Target.Window == nil ||
		!reply.matches(a.process, 0) || json.Unmarshal(reply.Data, dst) != nil {
		return 0
	}
	return *reply.Target.Window
}

func (a *application) typeText(ctx context.Context, window int, text string) bool {
	// Peekaboo interprets backslash escapes as keys, even in synthOnly mode.
	return a.peekTarget(ctx, nil, &a.process, window, "type", strings.ReplaceAll(text, `\`, `\\`),
		"--pid", strconv.Itoa(a.PID), "--foreground", "--input-strategy", "synthOnly", "--accept-dispatched")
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
	binary string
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

func (p *plan) launch(ctx context.Context, w *workspace, r *result, check func(string, func() bool) bool) bool {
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
	r.Session.PID, r.Session.Start = a.PID, a.Start
	// The approved image owns the app-specific protected operation. Never
	// mistake Peekaboo's grant or a successful launch for app permission.
	for _, name := range r.AppChecks {
		if !check("app_"+name, func() bool {
			ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			out, code := w.execute(ctx, nil, "exec", "probe", "/usr/local/libexec/atelier-test-"+name, dest, strconv.Itoa(a.PID), pin.Build)
			// Only an explicit denial by the reviewed guest probe can
			// invalidate an image. Recheck process identity for both outcomes.
			if code == 77 && out == name+"-denied\n" && a.running(ctx, false) && ctx.Err() == nil {
				r.DeniedCheck = name
				return false
			}
			return code == 0 && out == name+"-ok\n" && a.running(ctx, false)
		}) {
			return false
		}
	}
	if p.verifyOnly {
		return true
	}
	return check("initial_capture", func() bool { return p.capture(ctx, w, r.Session) && a.running(ctx, false) })
}
