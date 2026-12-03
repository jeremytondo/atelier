package main

import (
	"encoding/json"
	"fmt"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/fleet"
	"github.com/jeremytondo/atelier/internal/rpc"
)

func newFleetCmd(g *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "fleet",
		Short: "See and call the tailnet's other Atelier servers through this one",
		Long: `The server follows the other Atelier servers on the tailnet that its owner
owns, keeping a live snapshot of each. list shows the peers and whether the
server is connected to them, status shows their cached snapshots, and call
forwards any method to one of them.

These ask the server -H names, this machine's by default. To talk to a peer
directly instead, use atelier -H <peer> api call.`,
		RunE: group,
	}
	cmd.AddCommand(newFleetListCmd(g), newFleetStatusCmd(g), newFleetCallCmd(g))
	return cmd
}

func newFleetListCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "list [--json]",
		Short: "List the fleet's peers and whether the server is connected to each",
		Long:  `Calls fleet.list. --json prints {"peers": [...]} as the API returns it.`,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			result, err := g.call(cmd, "fleet.list", nil)
			if err != nil {
				return err
			}
			if g.json {
				return printJSON(cmd.OutOrStdout(), result)
			}
			var list fleet.List
			if err := json.Unmarshal(result, &list); err != nil {
				return rpc.Errorf(rpc.CodeInternal, "decoding fleet.list: %v", err)
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "HOST\tSTATUS\tLAST SEEN\tENDPOINT\tERROR")
			for _, p := range list.Peers {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", p.Host, p.Status, seen(p.LastSeen), p.Endpoint, p.LastError)
			}
			return tw.Flush()
		},
	}
}

func newFleetStatusCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "status [PEER] [--json]",
		Short: "Show the fleet's cached snapshots, of every peer or one",
		Long: `Calls fleet.status, which the server answers from memory. --json prints
{"peers": [...]} as the API returns it, with each peer's identity,
capabilities, host.status and last event.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var p fleet.StatusParams
			if len(args) == 1 {
				p.Host = args[0]
			}
			params, err := json.Marshal(p)
			if err != nil {
				return err
			}
			result, err := g.call(cmd, "fleet.status", params)
			if err != nil {
				return err
			}
			if g.json {
				return printJSON(cmd.OutOrStdout(), result)
			}
			var st fleet.Status
			if err := json.Unmarshal(result, &st); err != nil {
				return rpc.Errorf(rpc.CodeInternal, "decoding fleet.status: %v", err)
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "HOST\tSTATUS\tROLE\tOS\tATELIER\tAPI\tLAST SEEN\tLAST EVENT")
			for _, s := range st.Peers {
				role, osName := "", ""
				if s.HostStatus != nil {
					role, osName = s.HostStatus.Role, s.HostStatus.OS+"/"+s.HostStatus.Arch
				}
				api, event := "", ""
				if s.APIRevision > 0 {
					api = fmt.Sprint(s.APIRevision)
				}
				if s.LastEvent != nil {
					event = s.LastEvent.Topic
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", s.Host, s.Status, role, osName, s.AtelierVersion, api, seen(s.LastSeen), event)
			}
			return tw.Flush()
		},
	}
}

func newFleetCallCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "call PEER METHOD [JSON | @FILE | -]",
		Short: "Call any method on a peer, through the server's connection to it",
		Long: `Calls fleet.call, which forwards METHOD to PEER with params given inline as a
JSON object, read from @FILE, or read from standard input with -. Without
params, it sends {}.

The peer's result is printed as JSON, as atelier api call prints it, and its
errors exit with the code their error.data.code maps to. Only a local server
forwards: over Tailscale, fleet.call is refused.`,
		Example: `  atelier fleet call ws1 host.status
  atelier fleet call ws1 os.update '{"reboot": false}'
  atelier fleet call ws1 op.wait '{"op_id": "op_01J...", "timeout": "15m"}' --timeout 16m`,
		Args: cobra.RangeArgs(2, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			var arg string
			if len(args) == 3 {
				arg = args[2]
			}
			params, err := readParams(arg, len(args) == 3, cmd.InOrStdin())
			if err != nil {
				return err
			}
			body, err := json.Marshal(fleet.CallParams{Host: args[0], Method: args[1], Params: params})
			if err != nil {
				return err
			}
			result, err := g.call(cmd, "fleet.call", body)
			if err != nil {
				return err
			}
			return printJSON(cmd.OutOrStdout(), result)
		},
	}
}

// seen formats a last_seen time, or - if there's none.
func seen(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.Local().Format(time.RFC3339)
}
