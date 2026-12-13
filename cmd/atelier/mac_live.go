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
	window := group("window", "Inspect and focus numbered windows on the current Desktop")
	space := group("space", "Navigate Spaces by Mission Control position or Desktop number")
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
			Method: def, MinRevision: 7, Missing: g.missingMacMethod,
			Detail: detail, Example: "  atelier " + example,
			Result: func(cmd *cobra.Command, _ map[string]any, raw json.RawMessage) error {
				if g.json {
					return printJSON(cmd.OutOrStdout(), raw)
				}
				return printMacResult(cmd.OutOrStdout(), name, raw)
			},
		}.command(g))
	}
	add(parent, "notify", `mac notify title="Build complete" body="42 tests passed"`)
	add(app, "app.open", "-S mini mac app open bundle_id=com.apple.Safari")
	add(window, "window.list", "mac window list")
	add(window, "window.focus", "-S mini mac window focus slot=2 --json")
	add(space, "space.list", "mac space list")
	add(space, "space.focus", "mac space focus desktop=2")
}

// Only diagnose an absent method during discovery. A not_found response to
// the action itself names a missing target and must pass through unchanged.
func (g *globalFlags) missingMacMethod(cmd *cobra.Command, method string) error {
	var who server.Whoami
	if err := g.callInto(cmd, "server.whoami", &who); err != nil {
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

func printMacResult(w io.Writer, method string, raw json.RawMessage) error {
	var r struct {
		Delivered, Opened, Focused, Changed bool
		Reason, Name, Display               string
		OnDesktop                           bool `json:"on_desktop"`
		Windows                             []struct {
			Slot, ID         int
			App, Title       string
			Visible, Focused bool
		}
		Spaces []struct {
			Position, ID int
			Desktop      int `json:"desktop_number"`
			Name         string
			Current      bool
		}
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return rpc.Errorf(rpc.CodeUnavailable, "invalid mac.%s result: %v", method, err)
	}
	var out strings.Builder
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
	case "window.focus":
		if r.Focused {
			out.WriteString("Window focused.\n")
		} else {
			out.WriteString("Window focus did not change.\n")
		}
	case "space.focus":
		if r.Changed {
			out.WriteString("Switched Space.\n")
		} else {
			out.WriteString("Already on that Space.\n")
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
	_, err := io.WriteString(w, out.String())
	return err
}
