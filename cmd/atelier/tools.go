package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/miseapi"
	"github.com/jeremytondo/atelier/internal/op"
	"github.com/jeremytondo/atelier/internal/rpc"
)

func newToolsCmd(g *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "tools",
		Short: "Inspect and upgrade global mise tools on the selected server",
		RunE:  g.group,
	}
	methods := miseapi.CommandMethods()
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
			Example:  "  atelier tools status\n  atelier -S mini tools status tools=node bump=true --json",
			Validate: validate,
			Result:   g.toolsStatus,
		}.command(g),
		methodCommand{
			Method: methods["mise.upgrade"],
			Detail: `Upgrades only outdated global tools. With bump=true, mise can rewrite
the configured requests. Preview with tools status bump=true first.
Waits up to 15m for verification. --json prints the op.wait reply even on
failure. Check its result for partial changes. If contact is lost, inspect
op list and tools status on the same server before attempting another change.`,
			Example:  "  atelier -S mini tools upgrade tools=node tools=go",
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

func (g *globalFlags) toolsUpgrade(cmd *cobra.Command, _ map[string]any, raw json.RawMessage) error {
	start, err := decodeSnapshot("mise.upgrade", raw)
	if err != nil || start.OpID == "" || start.Kind != "mise.upgrade" {
		return rpc.NewError(rpc.CodeUnavailable, "invalid mise.upgrade reply. The upgrade may have started. Check op list on the same server")
	}
	const wait = 15 * time.Minute
	raw, s, err := g.callSnapshot(cmd, wait, "op.wait", op.WaitParams{OpID: start.OpID, Timeout: wait.String()})
	if err != nil {
		e := rpc.AsError(err)
		return rpc.Errorf(e.Data.Code, "upgrade outcome unknown. Check op wait %s on the same server. %s", start.OpID, e.Message)
	}
	var result miseapi.Result
	valid := s.OpID == start.OpID && s.Kind == start.Kind
	if s.State == op.Succeeded || s.Result != nil {
		valid = valid && json.Unmarshal(s.Result, &result) == nil &&
			result.Upgraded != nil && result.Unchanged != nil && result.Unverified != nil &&
			(result.Outdated != nil || result.VerificationError != "")
	}
	if !valid {
		return rpc.Errorf(rpc.CodeUnavailable, "invalid upgrade result. Check op get %s and tools status on the same server", start.OpID)
	}
	if g.json {
		if err := printJSON(cmd.OutOrStdout(), raw); err != nil {
			return err
		}
	} else if s.Result != nil {
		showUpgrade(cmd.OutOrStdout(), result)
	}
	return g.opEnded(cmd, s, "is still running after 15m. Wait again on the same server")
}

func showUpgrade(w io.Writer, result miseapi.Result) {
	for _, u := range result.Upgraded {
		fmt.Fprintf(w, "%s  %s → %s", u.Name, cmp.Or(u.From, "missing"), u.To)
		if u.RequestedBefore != u.RequestedAfter {
			fmt.Fprintf(w, "  (request %s → %s)", u.RequestedBefore, u.RequestedAfter)
		}
		fmt.Fprintln(w)
	}
	for _, v := range result.Unchanged {
		fmt.Fprintf(w, "%s  unchanged at %s (request %s)\n", v.Name, cmp.Or(v.Current, "missing"), v.Requested)
	}
	for _, v := range result.Unverified {
		fmt.Fprintf(w, "%s  %s → unknown (previous request %s)\n", v.Name, cmp.Or(v.Current, "missing"), v.Requested)
	}
	if result.Outdated != nil {
		for _, t := range *result.Outdated {
			fmt.Fprintf(w, "%s  still outdated (%s available)\n", t.Name, t.Latest)
		}
	}
	if result.VerificationError != "" {
		fmt.Fprintf(w, "Verification failed. Remaining updates unknown. %s\n", result.VerificationError)
	} else if !result.Attempted {
		fmt.Fprintln(w, "Nothing to upgrade.")
	}
}
