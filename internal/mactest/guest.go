package mactest

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// Only these fixed commands cross the guest-agent channel. Poll observations
// during boot and focus, never dispatch a second launch or input action.
func validateGuest(ctx context.Context, call func(context.Context, ...string) (string, bool), check func(string, func() bool) bool, editor *application) bool {
	exec := func(ctx context.Context, args ...string) (string, bool) {
		return call(ctx, append([]string{"exec", "probe"}, args...)...)
	}
	peek := func(ctx context.Context, args ...string) (json.RawMessage, bool) {
		args = append([]string{"/usr/bin/env", "PEEKABOO_NO_REMOTE=1", "/opt/homebrew/bin/peekaboo"}, args...)
		out, ok := exec(ctx, append(args, "--no-remote", "--json")...)
		var envelope struct {
			Success bool
			Data    json.RawMessage
		}
		if !ok || json.Unmarshal([]byte(out), &envelope) != nil || !envelope.Success {
			return nil, false
		}
		return envelope.Data, true
	}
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
	if !check("peekaboo_permissions", func() bool {
		data, ok := peek(ctx, "permissions", "status")
		var p struct {
			Source      string
			Permissions []struct {
				Name      string
				IsGranted bool
			}
		}
		if !ok || json.Unmarshal(data, &p) != nil || p.Source != "local" {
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
		data, ok := peek(ctx, "screen", "list")
		var d struct {
			Screens []struct{ Resolution struct{ Width, Height int } }
		}
		return ok && json.Unmarshal(data, &d) == nil && len(d.Screens) == 1 && d.Screens[0].Resolution.Width == 1440 && d.Screens[0].Resolution.Height == 900
	}) {
		return false
	}

	var png string
	if !check("screen_capture", func() bool {
		return poll(ctx, 15*time.Second, func(ctx context.Context) bool {
			// Never measure a file left by an earlier failed capture.
			png = "/tmp/atelier-" + rand.Text() + ".png"
			// Measure pixels here. Only the TextEdit checks need an AX tree.
			_, ok := peek(ctx, "see", "--mode", "screen", "--screen-index", "0", "--capture-engine", "sck", "--format", "png", "--path", png, "--no-elements")
			return ok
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

	file := "/tmp/atelier-" + rand.Text() + ".txt"
	textArea := func(ctx context.Context, want string) bool {
		selector, value := "--app", "TextEdit"
		if editor != nil {
			if !editor.running(ctx, true) {
				return false
			}
			selector, value = "--pid", strconv.Itoa(editor.PID)
		}
		data, ok := peek(ctx, "see", selector, value, "--capture-engine", "sck")
		var window struct {
			Elements []struct {
				AXRole string `json:"ax_role"`
				Value  string `json:"value"`
			} `json:"ui_elements"`
		}
		if !ok || json.Unmarshal(data, &window) != nil {
			return false
		}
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
		args := []string{"type", token}
		if editor != nil {
			args = append(args, "--pid", strconv.Itoa(editor.PID))
		}
		if _, ok := peek(ctx, append(args, "--foreground", "--input-strategy", "synthOnly", "--accept-dispatched")...); !ok {
			return false
		}
		return poll(ctx, 5*time.Second, func(ctx context.Context) bool { return textArea(ctx, token) })
	}) {
		return false
	}
	return editor == nil || check("hide_textedit", func() bool {
		if !editor.running(ctx, true) || !editor.peek(ctx, nil, "app", "hide", "--pid", strconv.Itoa(editor.PID)) {
			return false
		}
		return poll(ctx, 4*time.Second, func(ctx context.Context) bool { return editor.running(ctx, false) && editor.Hidden && !editor.Active })
	})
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
