package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/miseapi"
	"github.com/jeremytondo/atelier/internal/rpc"
)

func newToolsCmd(g *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "tools",
		Short: "Inspect and upgrade global mise tools on the selected server",
		RunE:  g.group,
	}
	methods := miseapi.CommandMethods()
	// Only the coordinator computes a guard from a retained preview.
	// Keep this RPC precondition out of manual upgrades and completion.
	delete(methods["mise.upgrade"].Params.Properties, "guard")
	validate := func(params map[string]any) error {
		var p miseapi.Params
		values, _ := params["tools"].([]any)
		for _, v := range values {
			p.Tools = append(p.Tools, v.(string))
		}
		return p.Validate()
	}
	cmd.AddCommand(
		methodCommand{
			Method: methods["mise.status"],
			Detail: `Shows installed versions and available updates within each request.
Use bump=true to preview the newest releases and proposed request changes.
This command never upgrades tools.`,
			Example:  "  atelier tools status\n  atelier --host mini tools status tools=node bump=true --json",
			Validate: validate,
			Result:   g.toolsStatus,
		}.command(g),
		methodCommand{
			Method: methods["mise.upgrade"],
			Detail: `Upgrades only outdated global tools. With bump=true, mise can rewrite
the configured requests. Preview with tools status bump=true first.
Waits up to 15m for verification. --json prints the job.wait reply even on
failure or cancellation. Check its result for partial changes. If contact is lost, inspect
job list and tools status on the same server before attempting another change.`,
			Example:  "  atelier --host mini tools upgrade tools=node tools=go",
			Validate: validate,
			Result:   g.toolsUpgrade,
		}.command(g),
	)
	return cmd
}

func (g *globalFlags) toolsStatus(cmd *cobra.Command, params map[string]any, raw json.RawMessage) error {
	var st miseapi.Status
	if json.Unmarshal(raw, &st) != nil || st.Tools == nil || st.Outdated == nil {
		return rpc.NewError(rpc.CodeUnavailable, "incomplete mise.status reply, global tool status is unknown")
	}
	if g.json {
		return printJSON(cmd.OutOrStdout(), raw)
	}
	w := cmd.OutOrStdout()
	if len(st.Tools) == 0 {
		_, err := fmt.Fprintln(w, "No matching global mise tools.")
		return err
	}
	updates := map[string]miseapi.Tool{}
	for _, t := range st.Outdated {
		updates[t.Name] = t
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	if params["bump"] == true {
		fmt.Fprintln(tw, "TOOL\tCURRENT\tREQUEST\tLATEST\tPROPOSED REQUEST")
	} else {
		fmt.Fprintln(tw, "TOOL\tCURRENT\tREQUEST\tALLOWED UPDATE")
	}
	for _, v := range st.Tools {
		t := updates[v.Name]
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s", v.Name, cmp.Or(v.Current, "missing"), v.Requested, orDash(t.Latest))
		if params["bump"] == true {
			fmt.Fprintf(tw, "\t%s", orDash(t.Bump))
		}
		fmt.Fprintln(tw)
	}
	if len(st.Outdated) == 0 {
		fmt.Fprintln(tw, "No outdated tools reported.")
	}
	if params["bump"] != true {
		fmt.Fprintln(tw, "Use tools status bump=true to preview changes to configured requests.")
	}
	return tw.Flush()
}

const toolsWait = 15 * time.Minute

func (g *globalFlags) toolsUpgrade(cmd *cobra.Command, _ map[string]any, raw json.RawMessage) error {
	start, err := decodeSnapshot("mise.upgrade", raw)
	if err != nil || start.JobID == "" || start.Kind != "mise.upgrade" {
		return rpc.NewError(rpc.CodeUnavailable, "invalid mise.upgrade reply. The upgrade may have started. Check job list on the same server")
	}
	raw, s, err := g.checkedWait(cmd, start, toolsWait)
	if err != nil {
		return err
	}
	var result miseapi.Result
	valid := true
	if s.State == job.Succeeded || s.Result != nil {
		valid = json.Unmarshal(s.Result, &result) == nil &&
			result.Upgraded != nil && result.Unchanged != nil && result.Unverified != nil &&
			(result.Outdated != nil || result.VerificationError != "")
	}
	if !valid {
		return rpc.Errorf(rpc.CodeUnavailable, "invalid upgrade result. %s and inspect tools status on the same server", g.waitHint(start))
	}
	if g.json {
		if err := g.printWait(cmd, raw, s); err != nil {
			return err
		}
	} else if s.Result != nil {
		showUpgrade(cmd.OutOrStdout(), result)
	}
	return g.jobEnded(cmd, s, "is still running after 15m")
}

func showUpgrade(w io.Writer, result miseapi.Result) {
	for _, u := range result.Upgraded {
		fmt.Fprintf(w, "%s  %s → %s", terminalField(u.Name), terminalField(cmp.Or(u.From, "missing")), terminalField(u.To))
		if u.RequestedBefore != u.RequestedAfter {
			fmt.Fprintf(w, "  (request %s → %s)", terminalField(u.RequestedBefore), terminalField(u.RequestedAfter))
		}
		fmt.Fprintln(w)
	}
	for _, v := range result.Unchanged {
		fmt.Fprintf(w, "%s  unchanged at %s (request %s)\n", terminalField(v.Name), terminalField(cmp.Or(v.Current, "missing")), terminalField(v.Requested))
	}
	for _, v := range result.Unverified {
		fmt.Fprintf(w, "%s  %s → unknown (previous request %s)\n", terminalField(v.Name), terminalField(cmp.Or(v.Current, "missing")), terminalField(v.Requested))
	}
	if result.Outdated != nil {
		for _, t := range *result.Outdated {
			fmt.Fprintf(w, "%s  still outdated (%s available)\n", terminalField(t.Name), terminalField(t.Latest))
		}
	}
	if result.VerificationError != "" {
		fmt.Fprintf(w, "Verification failed. Remaining updates unknown. %s\n", terminalField(result.VerificationError))
	} else if !result.Attempted {
		fmt.Fprintln(w, "Nothing to upgrade.")
	}
}
