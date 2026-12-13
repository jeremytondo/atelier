package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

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
	methods := serviceapi.CommandMethods()
	cmd.AddCommand(
		methodCommand{
			Method: methods["service.list"],
			Detail: `RUNNING is the version running now, INSTALLED the one a
restart would start, and NEEDS what the service needs, as the server says.
--json prints {"services": [...]} with unknowns left out.`,
			Result: g.serviceList,
		}.command(g),
		methodCommand{
			Method: methods["service.restart"],
			Detail: `Waits up to 2m, then prints the service state.
--json prints the op with the same exit codes as op wait.

Restarting atelier returns at once because it restarts the server itself.
Reconnect and check for a new instance ID with atelier status on the same server.`,
			Example: "  atelier -S mini service restart name=rex --json",
			Validate: func(params map[string]any) error {
				return serviceapi.RestartParams{Name: serviceapi.Name(params["name"].(string)), Force: params["force"] == true}.Validate()
			},
			Result: g.serviceRestart,
		}.command(g),
		methodCommand{
			Method: methods["service.repair"],
			Detail: `Waits up to 3m and reports T3's verdict.
--json prints the op with the same exit codes as op wait.

If T3 needs repair, t3 service install restarts its server and interrupts
running threads. Use -S local to repair T3 on this machine.`,
			Example: "  atelier -S local service repair name=t3",
			Result:  g.serviceRepair,
		}.command(g),
		methodCommand{
			Method: methods["service.logs"],
			Detail: `Prints the latest lines. With -f, follows new lines
for up to an hour and cancels the op when interrupted.
--json prints one JSON object per line (NDJSON) with line_no, time, stream and line.`,
			Example:    "  atelier service logs name=rex lines=20 -f",
			StreamLogs: true,
		}.command(g),
	)
	return cmd
}

func (g *globalFlags) serviceList(cmd *cobra.Command, _ map[string]any, raw json.RawMessage) error {
	if g.json {
		return printJSON(cmd.OutOrStdout(), raw)
	}
	var list serviceapi.List
	if err := json.Unmarshal(raw, &list); err != nil {
		return rpc.Errorf(rpc.CodeInternal, "decoding service.list: %v", err)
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
}

func (g *globalFlags) serviceRestart(cmd *cobra.Command, params map[string]any, raw json.RawMessage) error {
	s, err := decodeSnapshot("service.restart", raw)
	if err != nil {
		return err
	}
	if params["name"] == string(serviceapi.Atelier) {
		if g.json {
			return printJSON(cmd.OutOrStdout(), raw)
		}
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "Restarting the server (op %s): it goes away in a moment, so reconnect and check that atelier -S %s status shows a new instance ID.\n", s.OpID, cmp.Or(g.server, "local"))
		return err
	}
	return g.waitResult(cmd, s.OpID, restartWait, func(data json.RawMessage) error {
		var svc serviceapi.Service
		if err := json.Unmarshal(data, &svc); err != nil {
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
		return nil
	})
}

func (g *globalFlags) serviceRepair(cmd *cobra.Command, _ map[string]any, raw json.RawMessage) error {
	s, err := decodeSnapshot("service.repair", raw)
	if err != nil {
		return err
	}
	return g.waitResult(cmd, s.OpID, repairWait, func(data json.RawMessage) error {
		var res serviceapi.RepairResult
		if err := json.Unmarshal(data, &res); err != nil {
			return rpc.Errorf(rpc.CodeInternal, "decoding service.repair's result: %v", err)
		}
		if res.Repaired {
			fmt.Fprintf(cmd.OutOrStdout(), "Repaired %s with %s: %s\n", res.Name, res.Command, res.Verdict.Detail)
		} else {
			fmt.Fprintf(cmd.OutOrStdout(), "Nothing to repair: %s\n", res.Verdict.Detail)
		}
		return nil
	})
}

// orDash is s, or - when it's empty.
func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
