package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/fleet"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
)

// The upgrade command previews by default. A confirmation accepts only
// the returned token, never a new selection alongside it.
func (g *globalFlags) fleetToolsCmd(defs map[string]rpc.MethodDefinition) *cobra.Command {
	group := &cobra.Command{Use: "tools", Short: "Preview and confirm global mise upgrades through the local server", RunE: g.group}
	preview := methodCommand{Method: defs["fleet.tools.preview"], Result: g.fleetPreview}.command(g)
	change := methodCommand{Method: defs["fleet.tools.upgrade"], Detail: "Waits up to 16m. Reopen with job get or job wait on this coordinator. Use fleet tools recover job_id=... to recheck known target jobs without replaying changes.", Result: g.fleetUpgrade}.command(g)
	change.Use = "upgrade [" + strings.TrimSuffix(strings.TrimPrefix(preview.Use, "preview "), " [--json]") + " | confirm=STRING [--no-wait]] [--json]"
	change.Short = "Preview global upgrades, then confirm that exact preview once"
	change.Long = "By default this calls fleet.tools.preview and makes no changes. Repeat hosts= and tools= to select a subset. Omit both to preview all. Check every target and reason. A preview has eight seconds for live reads. A cold mise read may take longer. Timed-out hosts are skipped. Supply confirm= alone within ten minutes. A completed wait exits 8 for mixed results or failures and 11 for uncertainty.\n\n" + preview.Long + "\n\n" + change.Long
	change.Example = "  atelier fleet tools upgrade hosts=mini hosts=dev tools=node\n  atelier fleet tools upgrade confirm=preview_ABC --no-wait"
	run := change.RunE
	change.RunE = func(cmd *cobra.Command, args []string) error {
		for _, a := range args {
			if strings.HasPrefix(a, "confirm=") {
				return run(cmd, args)
			}
		}
		if noWait(cmd) {
			return rpc.NewError(rpc.CodeBadRequest, "--no-wait requires confirm=PREVIEW_ID")
		}
		return preview.RunE(cmd, args)
	}
	complete := change.ValidArgsFunction
	change.ValidArgsFunction = func(cmd *cobra.Command, args []string, prefix string) ([]string, cobra.ShellCompDirective) {
		if noWait(cmd) || len(args) > 0 && strings.HasPrefix(args[0], "confirm=") {
			return complete(cmd, args, prefix)
		}
		if len(args) > 0 {
			return preview.ValidArgsFunction(cmd, args, prefix)
		}
		a, d := complete(cmd, args, prefix)
		b, _ := preview.ValidArgsFunction(cmd, args, prefix)
		return append(a, b...), d
	}
	group.AddCommand(change, methodCommand{Method: defs["fleet.tools.recover"], Detail: "Inspect saved targets and retry only reads for interrupted waits. Check host_id before following a target job. This never resumes dispatch. Exits 8 for failures or skips and 11 for uncertainty.", Example: "  atelier fleet tools recover job_id=job_01J", Result: g.fleetRecover}.command(g))
	return group
}

func (g *globalFlags) fleetPreview(cmd *cobra.Command, _ map[string]any, raw json.RawMessage) error {
	var p fleet.Preview
	if json.Unmarshal(raw, &p) != nil || p.PreviewID == "" || len(p.Targets) == 0 {
		return rpc.NewError(rpc.CodeUnavailable, "invalid fleet preview")
	}
	if g.json {
		return printJSON(cmd.OutOrStdout(), raw)
	}
	w := cmd.OutOrStdout()
	for _, t := range p.Targets {
		fmt.Fprintf(w, "%s  host_id=%s  %s  eligible=%t  %s\n", terminalField(t.Host), terminalField(orDash(t.HostID)), memberState(t.ListEntry), t.Eligible, terminalField(t.Reason))
		printFleetTools(w, t.Tools)
	}
	if terminalField(p.PreviewID) != p.PreviewID || terminalField(g.targetName()) != g.targetName() {
		fmt.Fprintf(w, "Preview only. Expires %s. Check the coordinator and preview ID with --json before confirming.\n", p.ExpiresAt.Format(time.RFC3339))
		return nil
	}
	fmt.Fprintf(w, "Preview only. Expires %s. Confirm once on this coordinator with\natelier -S %s fleet tools upgrade confirm=%s\n", p.ExpiresAt.Format(time.RFC3339), shellArg(g.targetName()), shellArg(p.PreviewID))
	return nil
}

func (g *globalFlags) fleetUpgrade(cmd *cobra.Command, _ map[string]any, raw json.RawMessage) error {
	start, err := startedJob("fleet.tools.upgrade", raw)
	if err != nil {
		return err
	}
	result, s, err := g.checkedWait(cmd, start, 16*time.Minute)
	if err != nil {
		return err
	}
	if g.json {
		err = g.printWait(cmd, result, s)
	} else {
		err = g.printJob(cmd.OutOrStdout(), s)
	}
	if err != nil {
		return err
	}
	return g.jobEnded(cmd, s, "is still running after 16m")
}

func (g *globalFlags) fleetRecover(cmd *cobra.Command, params map[string]any, raw json.RawMessage) error {
	var r fleet.Recovery
	if json.Unmarshal(raw, &r) != nil || r.JobID != params["job_id"] || r.Targets == nil {
		return rpc.NewError(rpc.CodeUnavailable, "invalid fleet job recovery")
	}
	if g.json {
		if err := printJSON(cmd.OutOrStdout(), raw); err != nil {
			return err
		}
	} else {
		fmt.Fprintln(cmd.OutOrStdout(), "Coordinator job", terminalField(r.JobID))
		g.printFleetOutcomes(cmd.OutOrStdout(), r.Upgrade)
	}
	if state := r.Upgrade.State(); state != job.Succeeded {
		return exitError{jobExit(state)}
	}
	return nil
}

func (g *globalFlags) printFleetOutcomes(w io.Writer, u fleet.Upgrade) {
	fmt.Fprintln(w, "Preview", terminalField(u.PreviewID))
	for _, t := range u.Targets {
		fmt.Fprintf(w, "%s  host_id=%s  %s  %s\n", terminalField(t.Host), terminalField(orDash(t.HostID)), terminalField(t.State), terminalField(t.Reason))
		if t.JobID != "" {
			if target := g.fleetJobTarget(t); target != "" {
				fmt.Fprintf(w, "  Verify host_id on the original host before checking atelier -S %s job get job_id=%s and atelier -S %s tools status\n", target, shellArg(t.JobID), target)
			} else {
				fmt.Fprintf(w, "  Target job_id=%q. Verify the original endpoint and host_id before checking this job.\n", t.JobID)
			}
		}
		if t.Result != nil {
			showUpgrade(w, *t.Result)
		} else {
			printFleetTools(w, t.Tools)
		}
	}
}

// A short name such as "local" could address a different machine. A
// coordinator's Unix socket is only meaningful on that same machine.
func (g *globalFlags) fleetJobTarget(t fleet.Outcome) string {
	if terminalField(t.JobID) != t.JobID || terminalField(t.Endpoint) != t.Endpoint {
		return ""
	}
	if t.Self {
		if terminalField(g.targetName()) != g.targetName() {
			return ""
		}
		return shellArg(g.targetName())
	}
	u, err := url.Parse(t.Endpoint)
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	switch u.Scheme {
	case "http", "https":
		if u.Hostname() != "" {
			return shellArg(t.Endpoint)
		}
	case "unix":
		if !g.remote() && strings.HasPrefix(t.Endpoint, "unix:///") {
			return shellArg(t.Endpoint)
		}
	}
	return ""
}

var plainArg = regexp.MustCompile(`^[a-zA-Z0-9_@./:+%-]+$`)

func shellArg(value string) string {
	if plainArg.MatchString(value) {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}
