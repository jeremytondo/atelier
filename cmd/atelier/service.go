package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/op"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/serviceapi"
)

const (
	// restartWait is how long service restart waits for the restart.
	restartWait = 2 * time.Minute
	// repairWait is how long service repair waits for the repair, longer
	// than its worst case: t3 service status (30s), then t3 service install
	// and the status after it (2m).
	repairWait = 3 * time.Minute
	// cancelWait bounds service logs -f canceling its op.
	cancelWait = 5 * time.Second
)

func newServiceCmd(g *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "service",
		Short: "Show, restart, repair and read the logs of the user services Atelier manages",
		Long: `The server manages three user services: atelier (itself), rex and t3, as
systemd user units on Linux and launchd agents on macOS. The CLI calls
service.list, service.restart, service.repair and service.logs on the
selected server.`,
		RunE: g.group,
	}
	cmd.AddCommand(newServiceListCmd(g), newServiceRestartCmd(g), newServiceRepairCmd(g), newServiceLogsCmd(g))
	return cmd
}

func newServiceListCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "list [--json]",
		Short: "List the managed services, their state and versions",
		Long: `Calls service.list. RUNNING is the version running now, INSTALLED the one a
restart would start, and NEEDS what the service needs, as the server says:
restart (they differ), repair (T3 says its service needs it) or update (a
newer version is out). --json prints {"services": [...]} as the API returns
it, with unknowns left out.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			list, printed, err := callOrPrint[serviceapi.List](g, cmd, "service.list", nil)
			if printed || err != nil {
				return err
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "NAME\tUNIT\tSTATE\tPID\tSINCE\tRUNNING\tINSTALLED\tCHANNEL\tNEEDS\tERROR")
			for _, s := range list.Services {
				pid, since := "", ""
				if s.PID != 0 {
					pid = strconv.Itoa(s.PID)
				}
				if !s.Since.IsZero() {
					since = s.Since.Local().Format(time.DateTime)
				}
				v := s.Versions
				needs := strings.Join(serviceapi.Needs(v, s.Verdict), ", ")
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", s.Name, s.Unit, s.State, pid, since,
					orDash(v.Running), orDash(v.Installed), orDash(v.Channel), orDash(needs), s.Error)
			}
			return tw.Flush()
		},
	}
}

func newServiceRestartCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "restart NAME [--json]",
		Short: "Restart atelier, rex or t3, and wait for it",
		Long: `Calls service.restart, then waits for its op, up to 2m, and prints the
service's state once restarted; with --json, the op as op wait prints it, and
the exit code says how it ended, as op wait's does.

Restarting atelier restarts the server itself, so it doesn't wait: it says
so (with --json, prints the op) and returns, and the server goes away a
second later. Run atelier status with the same server selection to check
for a new instance ID.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			result, s, err := g.callSnapshot(cmd, 0, "service.restart", serviceapi.RestartParams{Name: serviceapi.Name(args[0])})
			if err != nil {
				return err
			}
			if args[0] == string(serviceapi.Atelier) {
				if g.json {
					return printJSON(cmd.OutOrStdout(), result)
				}
				_, err := fmt.Fprintf(cmd.OutOrStdout(), "Restarting the server (op %s): it goes away in a moment, so reconnect and check that atelier -S %s status shows a new instance ID.\n", s.OpID, cmp.Or(g.server, "local"))
				return err
			}
			result, s, err = g.callSnapshot(cmd, restartWait, "op.wait", op.WaitParams{OpID: s.OpID, Timeout: restartWait.String()})
			if err != nil {
				return err
			}
			if g.json {
				if err := printJSON(cmd.OutOrStdout(), result); err != nil {
					return err
				}
			} else if s.State == op.Succeeded {
				var svc serviceapi.Service
				if err := json.Unmarshal(s.Result, &svc); err != nil {
					return rpc.Errorf(rpc.CodeInternal, "decoding service.restart's result: %v", err)
				}
				state := svc.State
				if svc.PID != 0 {
					state += fmt.Sprintf(" (pid %d)", svc.PID)
				}
				if svc.Error != "" {
					state += ": " + svc.Error
				}
				fmt.Fprintf(cmd.OutOrStdout(), "Restarted %s: %s\n", svc.Unit, state)
			}
			return g.opEnded(cmd, s, fmt.Sprintf("is still running after %s", restartWait))
		},
	}
}

func newServiceRepairCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "repair NAME [--json]",
		Short: "Repair t3's service, as T3's own status says to, and wait for it",
		Long: `Calls service.repair, then waits for its op, up to 3m, and prints how T3's
service stands after; with --json, the op as op wait prints it, and the exit
code says how it ended, as op wait's does. Only t3 has a repair.

When t3 service status says the service needs an update or repair, it runs
t3 service install with the build T3 names, only from T3's runtime/versions,
else with ~/.local/bin/t3. That restarts T3's server, which interrupts every
thread running in it. Use -S local to repair T3 on this machine.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			_, s, err := g.callSnapshot(cmd, 0, "service.repair", serviceapi.RepairParams{Name: serviceapi.Name(args[0])})
			if err != nil {
				return err
			}
			result, s, err := g.callSnapshot(cmd, repairWait, "op.wait", op.WaitParams{OpID: s.OpID, Timeout: repairWait.String()})
			if err != nil {
				return err
			}
			if g.json {
				if err := printJSON(cmd.OutOrStdout(), result); err != nil {
					return err
				}
			} else if s.State == op.Succeeded {
				var res serviceapi.RepairResult
				if err := json.Unmarshal(s.Result, &res); err != nil {
					return rpc.Errorf(rpc.CodeInternal, "decoding service.repair's result: %v", err)
				}
				if res.Repaired {
					fmt.Fprintf(cmd.OutOrStdout(), "Repaired %s with %s: %s\n", res.Name, res.Command, res.Verdict.Detail)
				} else {
					fmt.Fprintf(cmd.OutOrStdout(), "Nothing to repair: %s\n", res.Verdict.Detail)
				}
			}
			return g.opEnded(cmd, s, fmt.Sprintf("is still running after %s", repairWait))
		},
	}
}

// orDash is s, or - when it's empty.
func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func newServiceLogsCmd(g *globalFlags) *cobra.Command {
	var lines int
	var follow bool
	cmd := &cobra.Command{
		Use:   "logs NAME [-n LINES] [-f] [--json]",
		Short: "Print the latest lines of atelier's, rex's or t3's log, or follow it",
		Long: `Calls service.logs, then prints its op's lines as op logs -f does. With -f,
it keeps printing new lines until interrupted, then cancels the op; the
server stops following on its own after an hour.

--json prints one JSON object per line (NDJSON): {"line_no", "time",
"stream", "line"}.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			_, s, err := g.callSnapshot(cmd, 0, "service.logs", serviceapi.LogsParams{Name: serviceapi.Name(args[0]), Lines: &lines, Follow: follow})
			if err != nil {
				return err
			}
			ended, err := g.followLogs(cmd, s.OpID)
			if follow && !ended {
				// Interrupted, or failed: stop following on the server too.
				cancelOp(g, cmd, s.OpID)
			}
			return err
		},
	}
	cmd.Flags().IntVarP(&lines, "lines", "n", serviceapi.DefaultLines, fmt.Sprintf("how many of the latest lines to print, up to %d", serviceapi.MaxLines))
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "keep printing new lines until interrupted")
	return cmd
}

// cancelOp asks the server to cancel op id, for up to cancelWait, even once
// the command's context has ended, and ignores how that goes.
func cancelOp(g *globalFlags, cmd *cobra.Command, id string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(cmd.Context()), cancelWait)
	defer cancel()
	c, err := g.connect(ctx)
	if err != nil {
		return
	}
	defer c.Close()
	params, _ := json.Marshal(op.CancelParams{OpID: id})
	c.Call(ctx, "op.cancel", params)
}
