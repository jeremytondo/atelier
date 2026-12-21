package mactest

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/jeremytondo/atelier/internal/rpc"
)

func guestFailure(check string) error {
	var advice string
	switch check {
	case "peekaboo_permissions":
		advice = "Verify guest agent Accessibility, Screen Recording and Event Synthesizing on an offline candidate. Renew consent there and revalidate"
	case "initial_capture", "capture", "screen_capture", "screen_capture_1440x900":
		advice = "Check guest agent Screen Recording and ScreenCaptureKit consent on an offline candidate and revalidate"
	case "textedit", "foreground_typing", "textedit_identity_before_quit", "quit_textedit":
		advice = "Check guest agent Accessibility and Event Synthesizing on an offline candidate and revalidate"
	default:
		if name, ok := strings.CutPrefix(check, "app_"); ok {
			return rpc.Errorf(rpc.CodeUnavailable, "guest check failed at %s. Inspect denied_check, app startup, identity, unexpected prompts, %s permission and atelier-test-%s on a separate offline candidate. Check for an app regression with a different signed build before renewing consent", check, name, name)
		}
		return rpc.Errorf(rpc.CodeUnavailable, "guest validation failed at %s", check)
	}
	return rpc.Errorf(rpc.CodeUnavailable, "guest check failed at %s. %s", check, advice)
}

// Use fixed commands for readiness. Poll observations
// during boot and focus, never dispatch a second launch or input action.
func (w *workspace) validateGuest(ctx context.Context, check func(string, func() bool) bool) bool {
	exec := w.guest
	if !check("guest_agent_aqua", func() bool {
		return poll(ctx, 90*time.Second, func(ctx context.Context) bool {
			out, ok := exec(ctx, "/bin/launchctl", "managername")
			return ok && out == "Aqua"
		})
	}) {
		return false
	}
	if !check("macos_27", func() bool {
		out, ok := exec(ctx, "/usr/bin/sw_vers", "-productVersion")
		return ok && strings.HasPrefix(out, "27.")
	}) {
		return false
	}
	if !check("sip_enabled", func() bool {
		out, ok := exec(ctx, "/usr/bin/csrutil", "status")
		return ok && out == "System Integrity Protection status: enabled."
	}) {
		return false
	}
	if !check("gatekeeper_assessments_enabled", func() bool {
		out, ok := exec(ctx, "/usr/sbin/spctl", "--status")
		return ok && (out == "assessments enabled" || out == "assessments enabled\ndeveloper id enabled")
	}) {
		return false
	}
	if w.verifySharingOff && !check("screen_sharing_disabled", func() bool { return w.sharingOff(ctx) }) {
		return false
	}
	if w.attended {
		return true
	}
	if !check("peekaboo_permissions", func() bool {
		var p struct {
			Source      string
			Permissions []struct {
				Name      string
				IsGranted bool
			}
		}
		if !w.peek(ctx, &p, "permissions", "status") || p.Source != "local" {
			return false
		}
		required := map[string]bool{"Accessibility": true, "Screen Recording": true, "Event Synthesizing": true}
		for _, v := range p.Permissions {
			if v.IsGranted {
				delete(required, v.Name)
			}
		}
		return len(required) == 0
	}) {
		return false
	}
	if !check("display_1440x900", func() bool {
		var d struct {
			Screens []struct{ Resolution struct{ Width, Height int } }
		}
		return w.peek(ctx, &d, "screen", "list") && len(d.Screens) == 1 && d.Screens[0].Resolution.Width == 1440 && d.Screens[0].Resolution.Height == 900
	}) {
		return false
	}

	var png string
	if !check("screen_capture", func() bool {
		return poll(ctx, 15*time.Second, func(ctx context.Context) bool {
			// Never measure a file left by an earlier failed capture.
			png = "/tmp/atelier-" + rand.Text() + ".png"
			// Measure pixels here. Only the TextEdit checks need an AX tree.
			return w.captureScreen(ctx, png)
		})
	}) {
		return false
	}
	if !check("screen_capture_1440x900", func() bool {
		out, ok := exec(ctx, "/usr/bin/sips", "-g", "pixelWidth", "-g", "pixelHeight", png)
		return ok && strings.Contains(out, "pixelWidth: 1440\n") && strings.HasSuffix(out, "pixelHeight: 900")
	}) {
		return false
	}

	editor := &application{workspace: w, process: process{Bundle: textEditBundle}, binary: textEditBinary}
	if !check("textedit_absent_before_open", func() bool { return w.textEditAbsent(ctx, 0) }) {
		return false
	}
	var editorWindow int
	file := "/tmp/atelier-" + rand.Text() + ".txt"
	textArea := func(ctx context.Context, want string) bool {
		var window struct {
			Elements []struct {
				AXRole string `json:"ax_role"`
				Value  string `json:"value"`
			} `json:"ui_elements"`
		}
		if !editor.running(ctx, true) {
			return false
		}
		id := editor.see(ctx, &window)
		if id == 0 || editorWindow != 0 && editorWindow != id {
			return false
		}
		editorWindow = id
		for _, element := range window.Elements {
			if element.AXRole == "AXTextArea" && element.Value == want {
				return true
			}
		}
		return false
	}
	if !check("textedit", func() bool {
		if _, ok := exec(ctx, "/usr/bin/touch", file); !ok {
			return false
		}
		if _, ok := exec(ctx, "/usr/bin/open", "-a", "TextEdit", file); !ok {
			return false
		}
		return poll(ctx, 10*time.Second, func(ctx context.Context) bool { return textArea(ctx, "") })
	}) {
		return false
	}
	if !check("foreground_typing", func() bool {
		// A dispatched_unverified receipt alone proves nothing. Generate the
		// challenge after opening the document, then observe a fresh AX value.
		token := strings.ToLower(rand.Text())
		if !editor.running(ctx, true) || !editor.typeText(ctx, editorWindow, token) {
			return false
		}
		return poll(ctx, 5*time.Second, func(ctx context.Context) bool { return textArea(ctx, token) })
	}) {
		return false
	}
	return check("textedit_identity_before_quit", func() bool { return editor.running(ctx, false) }) &&
		check("quit_textedit", func() bool { return editor.quitTextEdit(ctx) }) &&
		check("textedit_exit", func() bool {
			return poll(ctx, 5*time.Second, func(ctx context.Context) bool { return w.textEditAbsent(ctx, editor.PID) })
		})
}

func (w *workspace) captureScreen(ctx context.Context, path string) bool {
	return w.peek(ctx, nil, "see", "--mode", "screen", "--screen-index", "0", "--capture-engine", "sck", "--format", "png", "--path", path, "--no-elements")
}

const textEditBundle = "com.apple.TextEdit"
const textEditBinary = "/System/Applications/TextEdit.app/Contents/MacOS/TextEdit"

func (w *workspace) textEditAbsent(ctx context.Context, pid int) bool {
	apps := w.appList(ctx)
	if len(apps) == 0 {
		return false
	}
	for _, app := range apps {
		if app.Bundle == textEditBundle || app.PID == pid {
			return false
		}
	}
	if pid == 0 {
		return true
	}
	out, code := w.execute(ctx, nil, "exec", "probe", "/bin/ps", "-ww", "-p", strconv.Itoa(pid), "-o", "comm=")
	return code == 1 && out == ""
}

// Only the system editor opened for this isolated typing proof can be
// quit. Peekaboo reports successful quits per target, not in target_receipt.
func (a *application) quitTextEdit(ctx context.Context) bool {
	if a.Bundle != textEditBundle || a.binary != textEditBinary || a.PID <= 1 || a.Start == "" {
		return false
	}
	reply, code := a.peekReply(ctx, "app", "quit", "--pid", strconv.Itoa(a.PID), "--expected-process-start-identity", a.Start, "--force")
	var data struct {
		Results []struct {
			PID     int
			Start   string `json:"process_start_identity_decimal"`
			Success bool
		}
	}
	if !reply.succeeded(code) || !reply.matches(a.process, 0) || reply.Effect != "confirmed" ||
		reply.Outcome.State != "confirmed_change" || json.Unmarshal(reply.Data, &data) != nil || len(data.Results) != 1 {
		return false
	}
	result := data.Results[0]
	return result.Success && result.PID == a.PID && result.Start == a.Start
}

func poll(ctx context.Context, limit time.Duration, ready func(context.Context) bool) bool {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for ctx.Err() == nil {
		if ready(ctx) {
			return ctx.Err() == nil
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(time.Second):
		}
	}
	return false
}
