package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/mac"
)

// Use the exact registration bundled with the app, even on Linux and offline.
var macMethods = sync.OnceValue(func() map[string]rpc.MethodDefinition {
	_, methods, err := server.ParseProviderRegistration([]byte(mac.Registration))
	if err != nil {
		panic(err)
	}
	reg := rpc.New(nil)
	if _, err := reg.AddBatch(methods); err != nil {
		panic(err)
	}
	defs := map[string]rpc.MethodDefinition{}
	for _, def := range reg.StaticCatalog().Methods {
		if def.Capability == "mac" {
			defs[def.Name] = def
		}
	}
	return defs
})

func addMacLiveCommands(parent *cobra.Command, g *globalFlags) {
	group := func(name, summary string) *cobra.Command {
		cmd := &cobra.Command{Use: name, Short: summary, RunE: g.group}
		parent.AddCommand(cmd)
		return cmd
	}
	app := group("app", "Open a Mac app")
	window := group("window", "Inspect and manage numbered windows on the current Desktop")
	space := group("space", "Navigate Spaces by Mission Control position or Desktop number")
	desktop := group("desktop", "Create or delete a Desktop on a single display")
	quick := group("quick-app", "List and toggle configured Quick Apps")
	config := group("config", "Inspect or maintain the running app's configuration")
	add := func(cmd *cobra.Command, name, example string) {
		def := macMethods()["mac."+name]
		if def.Name == "" {
			panic("missing mac." + name + " registration")
		}
		detail := def.Description
		if def.Access == "local_only" {
			detail += "\n\nLocal only. Run on this Mac with -S local."
		}
		cmd.AddCommand(methodCommand{
			Method: def, Missing: g.missingMacMethod,
			Detail: detail, Example: "  atelier " + example,
			Result: func(cmd *cobra.Command, _ map[string]any, raw json.RawMessage) error {
				return printMacResult(cmd.OutOrStdout(), name, raw, g.json)
			},
		}.command(g))
	}
	add(parent, "notify", `mac notify title="Build complete" body="42 tests passed"`)
	add(app, "app.open", "-S mini mac app open bundle_id=com.apple.Safari")
	add(window, "window.list", "mac window list")
	add(window, "window.focus", "-S mini mac window focus slot=2 --json")
	add(window, "window.cycle", "mac window cycle direction=previous")
	add(window, "window.move", "mac window move offset=-1")
	add(window, "window.arrange", "mac window arrange arrangement=left")
	add(space, "space.list", "mac space list")
	add(space, "space.focus", "mac space focus desktop=2")
	add(space, "space.next", "mac space next")
	add(space, "space.previous", "mac space previous")
	add(space, "space.move", "mac space move from=1 to=3")
	add(space, "space.shift", "mac space shift offset=-1")
	add(desktop, "desktop.create", "mac desktop create")
	add(desktop, "desktop.delete", "mac desktop delete id=17")
	add(quick, "quick_app.list", "mac quick-app list")
	add(quick, "quick_app.toggle", `mac quick-app toggle app="Notes"`)
	for _, action := range []string{"show", "check", "path", "init", "reload"} {
		add(config, "config."+action, "mac config "+action)
	}
}

// Only diagnose an absent method during discovery. A not_found response to
// the action itself names a missing target and must pass through unchanged.
func (g *globalFlags) missingMacMethod(cmd *cobra.Command, method string) error {
	var who server.Whoami
	if err := g.callInto(cmd, "server.whoami", &who); err != nil {
		switch rpc.AsError(err).Data.Code {
		case rpc.CodeNotFound, rpc.CodeRefused, rpc.CodeNotSupported:
			return rpc.Errorf(rpc.CodeNotSupported, "%s is unavailable to this caller on the selected server", method)
		}
		return err
	}
	for _, capability := range who.Capabilities {
		if capability == "mac" {
			return rpc.Errorf(rpc.CodeNotSupported, "%s is missing from the connected Mac provider. Check atelier api list on this target and update Atelier.app", method)
		}
	}
	switch who.Role {
	case "mac":
		return rpc.Errorf(rpc.CodeNotSupported, "%s is unavailable because Atelier.app is not registered. Open the app on %s and check its server connection", method, who.Host)
	case "vm", "workstation":
		return rpc.Errorf(rpc.CodeNotSupported, "%s requires a Mac. Select a Mac with -S and check atelier whoami on that target", method)
	}
	return rpc.Errorf(rpc.CodeNotSupported, "%s is unavailable. Check atelier whoami and open Atelier.app on the selected Mac", method)
}

func printMacResult(w io.Writer, method string, raw json.RawMessage, asJSON bool) error {
	var r struct {
		Delivered, Opened, Changed, Shown, Switched, Valid bool
		ID                                                 int64
		DestinationID                                      int64 `json:"destination_id"`
		Path, Report, App                                  string
		Problems                                           []struct{ Location, Message string }
		Apps                                               []struct {
			App, Name, Leader, Shortcut, Problem string
			Shown                                bool
		}
		Reason, Name, Display string
		OnDesktop             bool `json:"on_desktop"`
		Windows               []struct {
			Slot, ID         int64
			App, Title       string
			Visible, Focused bool
		}
		Spaces []struct {
			Position, ID int64
			Desktop      int64 `json:"desktop_number"`
			Name         string
			Current      bool
		}
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return rpc.Errorf(rpc.CodeUnavailable, "invalid mac.%s result: %v", method, err)
	}
	// A partial change or an invalid file has a useful RPC result even
	// though the command did not fully succeed. Keep it on stdout.
	var status error
	if method == "desktop.create" && !r.Switched || method == "config.check" && !r.Valid {
		status = exitError{1}
	}
	if asJSON {
		if err := printJSON(w, raw); err != nil {
			return err
		}
		return status
	}
	var out strings.Builder
	change := func(done, unchanged string) {
		if r.Changed {
			fmt.Fprintln(&out, done)
		} else {
			fmt.Fprintln(&out, unchanged)
		}
	}
	switch method {
	case "notify":
		if r.Delivered {
			out.WriteString("Notification delivered.\n")
		} else {
			fmt.Fprintf(&out, "Notification not delivered. %s\n", escapeControls(r.Reason))
		}
	case "app.open":
		if r.Opened {
			fmt.Fprintf(&out, "Opened %s.\n", escapeControls(r.Name))
		} else {
			out.WriteString("App did not open.\n")
		}
	case "window.focus", "window.cycle":
		change("Window focused.", "Window already focused.")
	case "window.move":
		change("Window order changed.", "Window order unchanged.")
	case "window.arrange":
		change("Applied window arrangement.", "Window arrangement unchanged.")
	case "space.focus", "space.next", "space.previous":
		change("Switched Space.", "Already on that Space.")
	case "space.move", "space.shift":
		change("Space order changed.", "Space order unchanged.")
	case "desktop.create":
		fmt.Fprintf(&out, "Created Desktop id=%d. ", r.ID)
		if r.Switched {
			out.WriteString("Switched to it.\n")
		} else {
			fmt.Fprintf(&out, "Switch unconfirmed. %s Check mac space list before retrying.\n", escapeControls(r.Reason))
		}
	case "desktop.delete":
		fmt.Fprintf(&out, "Deleted Desktop id=%d. Windows moved to Desktop id=%d.\n", r.ID, r.DestinationID)
	case "quick_app.list":
		if len(r.Apps) == 0 {
			out.WriteString("No Quick Apps configured.\n")
		}
		for _, app := range r.Apps {
			fmt.Fprintf(&out, "app=%s  shown=%t", escapeControls(app.App), app.Shown)
			for _, detail := range []string{app.Name, app.Leader, app.Shortcut, app.Problem} {
				if detail != "" {
					fmt.Fprintf(&out, "  %s", escapeControls(detail))
				}
			}
			out.WriteByte('\n')
		}
	case "quick_app.toggle":
		if r.Shown {
			fmt.Fprintf(&out, "Showing %s.\n", escapeControls(r.App))
		} else {
			fmt.Fprintf(&out, "Hid %s.\n", escapeControls(r.App))
		}
	case "config.path":
		fmt.Fprintln(&out, escapeControls(r.Path))
	case "config.init":
		change("Created configuration.", "Existing configuration preserved.")
	case "config.show":
		for _, line := range strings.Split(r.Report, "\n") {
			fmt.Fprintln(&out, escapeControls(line))
		}
	case "config.check", "config.reload":
		if method == "config.reload" {
			change("Reloaded configuration.", "Reloaded configuration. No changes.")
		} else if r.Valid {
			out.WriteString("Configuration valid.\n")
		} else {
			out.WriteString("Configuration has problems.\n")
		}
		for _, problem := range r.Problems {
			fmt.Fprintf(&out, "%s  %s\n", escapeControls(problem.Location), escapeControls(problem.Message))
		}
	case "window.list":
		if !r.OnDesktop {
			out.WriteString("The current Space is not a Desktop.\n")
		} else if len(r.Windows) == 0 {
			out.WriteString("No windows on this Desktop.\n")
		}
		for _, win := range r.Windows {
			fmt.Fprintf(&out, "slot=%d id=%d  %s  %s", win.Slot, win.ID, escapeControls(win.App), escapeControls(win.Title))
			if win.Focused {
				out.WriteString("  (focused)")
			}
			if !win.Visible {
				out.WriteString("  (hidden or minimized)")
			}
			out.WriteByte('\n')
		}
	case "space.list":
		fmt.Fprintf(&out, "Display %s in Mission Control order\n", escapeControls(r.Display))
		for _, space := range r.Spaces {
			fmt.Fprintf(&out, "position=%d id=%d", space.Position, space.ID)
			if space.Desktop != 0 {
				fmt.Fprintf(&out, " desktop=%d", space.Desktop)
			} else {
				out.WriteString("  (full-screen or Split View)")
			}
			fmt.Fprintf(&out, "  %s", escapeControls(space.Name))
			if space.Current {
				out.WriteString("  (current)")
			}
			out.WriteByte('\n')
		}
	default:
		return rpc.Errorf(rpc.CodeInternal, "no formatter for mac.%s", method)
	}
	if _, err := io.WriteString(w, out.String()); err != nil {
		return err
	}
	return status
}
