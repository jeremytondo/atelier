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

func (g *globalFlags) fleetToolsCmd(defs map[string]rpc.MethodDefinition) *cobra.Command {
	group := &cobra.Command{Use: "tools", Short: "Preview, confirm and check global mise upgrades through the local server", RunE: g.group}
	group.AddCommand(
		methodCommand{
			Method:  defs["fleet.tools.preview"],
			Detail:  "Repeat hosts= and tools= to select a subset. Omit both for all. Check every target and reason. Live reads have eight seconds. Timed-out hosts are skipped. To proceed, pass only the returned preview_id as confirm= to fleet tools upgrade on this coordinator.",
			Example: "  atelier --host @self fleet tools preview hosts=mini hosts=dev tools=node --json",
			Result:  g.fleetPreview,
		}.command(g),
		methodCommand{
			Method: defs["fleet.tools.upgrade"],
			Validate: func(params map[string]any) error {
				return (fleet.Confirm{Confirm: params["confirm"].(string)}).Validate()
			},
			Detail:  "Start with fleet tools preview. Confirm once on the same coordinator. Waits up to 16m. Exits 8 for failures or skips and 11 for uncertainty. Reopen with job wait job_id=ID timeout=16m on this coordinator. Use fleet tools recover on the finished job to recheck known target jobs without replaying changes.",
			Example: "  atelier --host @self fleet tools upgrade confirm=preview_ABC --no-wait --json",
			Result:  g.fleetUpgrade,
		}.command(g),
		methodCommand{
			Method:  defs["fleet.tools.recover"],
			Detail:  "Use the finished coordinator job ID. Verify host_id before following a target job. This never resumes dispatch. Exits 8 for failures or skips and 11 for uncertainty.",
			Example: "  atelier --host @self fleet tools recover job_id=job_01J --json",
			Result:  g.fleetRecover,
		}.command(g),
	)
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
	fmt.Fprintf(w, "Preview only. Expires %s. Confirm once on this coordinator with\natelier --endpoint %s fleet tools upgrade confirm=%s\n", p.ExpiresAt.Format(time.RFC3339), shellArg(g.targetName()), shellArg(p.PreviewID))
	return nil
}

const fleetUpgradeWait = 16 * time.Minute

func (g *globalFlags) fleetUpgrade(cmd *cobra.Command, _ map[string]any, raw json.RawMessage) error {
	start, err := startedJob("fleet.tools.upgrade", raw)
	if err != nil {
		return err
	}
	result, s, err := g.checkedWait(cmd, start, fleetUpgradeWait)
	if err != nil {
		return err
	}
	if err := g.printWait(cmd, result, s); err != nil {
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
				fmt.Fprintf(w, "  Verify host_id on the original host before checking atelier --endpoint %s job get job_id=%s and atelier --endpoint %s tools status\n", target, shellArg(t.JobID), target)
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
