package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/op"
	"github.com/jeremytondo/atelier/internal/rpc"
)

func newOpCmd(g *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "op",
		Short: "Inspect, wait for and cancel long-running operations",
		Long: `Methods that take a while, such as os.update, start an op and return its
op_id at once. wait waits for an op to end, with a deterministic exit code;
logs prints or follows its output; get describes it; list lists the server's
ops; and cancel stops one.`,
		RunE: group,
	}
	cmd.AddCommand(newOpListCmd(g), newOpGetCmd(g), newOpLogsCmd(g), newOpCancelCmd(g), newOpWaitCmd(g))
	return cmd
}

func newOpListCmd(g *globalFlags) *cobra.Command {
	var state string
	cmd := &cobra.Command{
		Use:   "list [--state STATE] [--json]",
		Short: "List the server's running and recently finished ops, newest first",
		Long:  `Calls op.list. --json prints {"ops": [...]} as the API returns it.`,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			params, err := json.Marshal(op.ListParams{State: op.State(state)})
			if err != nil {
				return err
			}
			result, err := g.call(cmd, "op.list", params)
			if err != nil {
				return err
			}
			if g.json {
				return printJSON(cmd.OutOrStdout(), result)
			}
			var list op.List
			if err := json.Unmarshal(result, &list); err != nil {
				return rpc.Errorf(rpc.CodeInternal, "decoding op.list: %v", err)
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "OP_ID\tKIND\tSTATE\tSTARTED")
			for _, s := range list.Ops {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", s.OpID, s.Kind, s.State, s.StartedAt.Local().Format(time.RFC3339))
			}
			return tw.Flush()
		},
	}
	cmd.Flags().StringVar(&state, "state", "", "only ops in this `state`: running, succeeded, failed or canceled")
	return cmd
}

func newOpGetCmd(g *globalFlags) *cobra.Command {
	var logs bool
	cmd := &cobra.Command{
		Use:   "get OP_ID [--logs] [--json]",
		Short: "Describe an op: its state, progress, and result or error",
		Long:  `Calls op.get. --json prints the op as the API returns it; --logs adds its most recent log lines.`,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			params, err := json.Marshal(op.GetParams{OpID: args[0], IncludeLogs: logs})
			if err != nil {
				return err
			}
			result, err := g.call(cmd, "op.get", params)
			if err != nil {
				return err
			}
			if g.json {
				return printJSON(cmd.OutOrStdout(), result)
			}
			s, err := decodeSnapshot("op.get", result)
			if err != nil {
				return err
			}
			if err := printOp(cmd.OutOrStdout(), s); err != nil {
				return err
			}
			if logs {
				fmt.Fprintln(cmd.OutOrStdout())
				return printLogs(cmd.OutOrStdout(), false, s.Logs)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&logs, "logs", false, "include the op's most recent log lines")
	return cmd
}

func newOpCancelCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "cancel OP_ID [--json]",
		Short: "Ask an op to stop",
		Long: `Calls op.cancel, which asks the op to stop and waits a few seconds for it to,
then describes it. Canceling an op that has ended changes nothing. If it's
still running, follow with atelier op wait.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			params, err := json.Marshal(op.CancelParams{OpID: args[0]})
			if err != nil {
				return err
			}
			result, err := g.call(cmd, "op.cancel", params)
			if err != nil {
				return err
			}
			if g.json {
				return printJSON(cmd.OutOrStdout(), result)
			}
			s, err := decodeSnapshot("op.cancel", result)
			if err != nil {
				return err
			}
			return printOp(cmd.OutOrStdout(), s)
		},
	}
}

func newOpWaitCmd(g *globalFlags) *cobra.Command {
	var wait time.Duration
	cmd := &cobra.Command{
		Use:   "wait OP_ID [--for DURATION] [--json]",
		Short: "Wait for an op to end, and exit with a code that says how it ended",
		Long: `Calls op.wait, which returns as soon as the op ends or --for passes, then
prints the op as JSON (indented on a terminal, one line when piped), with
"done" saying whether it ended. The exit code says how it ended:

` + opExitTable(true) + `

--for may be up to 24h; 0 checks once without waiting. --timeout bounds
connecting, and how long past --for the answer may take. Any other error
exits as the agent guide's table says (see atelier skill show), with nothing
on standard output.`,
		Example: `  atelier op wait op_01JE2Y5Q3M8V7K4N6R9T0W1X2Z --for 15m --json`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if wait < 0 || wait > op.MaxWait {
				return rpc.Errorf(rpc.CodeBadRequest, "--for %s must be from 0 to %s", wait, op.MaxWait)
			}
			params, err := json.Marshal(op.WaitParams{OpID: args[0], Timeout: wait.String()})
			if err != nil {
				return err
			}
			result, err := g.callWithin(cmd, wait, "op.wait", params)
			if err != nil {
				return err
			}
			s, err := decodeSnapshot("op.wait", result)
			if err != nil {
				return err
			}
			if err := printJSON(cmd.OutOrStdout(), result); err != nil {
				return err
			}
			return g.opEnded(cmd, s, fmt.Sprintf("is still running after --for %s", wait))
		},
	}
	cmd.Flags().DurationVar(&wait, "for", 10*time.Minute, "how long to wait for the op to end")
	return cmd
}

// opExitTable lists opExits for help, with the still-running exit if
// running.
func opExitTable(running bool) string {
	var b strings.Builder
	for _, e := range opExits {
		label := string(e.state)
		if e.state == op.Running {
			if !running {
				continue
			}
			label = "still running after --for"
		}
		fmt.Fprintf(&b, "  %d  %s\n", e.exit, label)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// opEnded exits with the status for how s ended, saying why on standard
// error unless --json. running says how a still-running op is described.
func (g *globalFlags) opEnded(cmd *cobra.Command, s op.Snapshot, running string) error {
	code := opExit(s.State)
	if code == 0 {
		return nil
	}
	if !g.json {
		why := running
		switch s.State {
		case op.Failed:
			why = "failed"
			if s.Error != nil {
				why += fmt.Sprintf(": %s: %s", s.Error.Code, s.Error.Message)
			}
		case op.Canceled:
			why = "was canceled"
		}
		fmt.Fprintf(cmd.ErrOrStderr(), "atelier: op %s %s\n", s.OpID, why)
	}
	return exitError{code}
}

func newOpLogsCmd(g *globalFlags) *cobra.Command {
	var follow bool
	cmd := &cobra.Command{
		Use:   "logs OP_ID [-f] [--json]",
		Short: "Print an op's log, or follow it until the op ends",
		Long: `Prints the op's most recent log lines (it keeps the last 2000, fewer if
they come to more than 512 KiB). With -f, it then prints each new line as it's
logged, until the op ends, and exits as op wait would:

` + opExitTable(false) + `

--json prints one JSON object per line (NDJSON), each flushed as it's written:
{"line_no", "time", "stream", "line"}. line_no counts the op's lines from 1;
stream is stdout, stderr or info.

--timeout bounds connecting and fetching the log, not following it.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if follow {
				return g.followLogs(cmd, args[0])
			}
			result, err := g.call(cmd, "op.get", logsParams(args[0]))
			if err != nil {
				return err
			}
			s, err := decodeSnapshot("op.get", result)
			if err != nil {
				return err
			}
			return printLogs(cmd.OutOrStdout(), g.json, s.Logs)
		},
	}
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "follow the log until the op ends")
	return cmd
}

// logsParams are op.get's params for op id with its log.
func logsParams(id string) json.RawMessage {
	params, _ := json.Marshal(op.GetParams{OpID: id, IncludeLogs: true})
	return params
}

// followLogs prints op id's log, then its new lines until it ends. It
// subscribes before fetching the log, so no line falls between the two, and
// prints each line once, by its line_no.
func (g *globalFlags) followLogs(cmd *cobra.Command, id string) error {
	out := cmd.OutOrStdout()
	var endpoint string
	last := 0
	err := g.follow(cmd, []string{op.Topic}, func(ctx context.Context, c *client.Client) (bool, error) {
		endpoint = c.Target().Endpoint
		result, err := c.Call(ctx, "op.get", logsParams(id))
		if err != nil {
			return false, err
		}
		s, err := decodeSnapshot("op.get", result)
		if err != nil {
			return false, err
		}
		if err := printLogs(out, g.json, s.Logs); err != nil {
			return false, err
		}
		last = s.LogLines
		if !s.Done() {
			return false, nil
		}
		return true, g.opEnded(cmd, s, "")
	}, func(ev rpc.Event) (bool, error) {
		var e op.Event
		if json.Unmarshal(ev.Data, &e) != nil || e.OpID != id {
			return false, nil
		}
		switch e.Kind {
		case op.EventLog:
			if e.LineNo <= last {
				return false, nil
			}
			last = e.LineNo
			return false, printLogs(out, g.json, []op.LogLine{{LineNo: e.LineNo, Time: ev.Time, Stream: e.Stream, Line: e.Line}})
		case op.EventDone:
			return true, g.opEnded(cmd, op.Snapshot{OpID: id, State: e.State, Error: e.Error}, "")
		}
		return false, nil
	})
	if errors.Is(err, io.EOF) {
		return rpc.Errorf(rpc.CodeUnavailable, "%s closed the event stream before op %s ended", endpoint, id)
	}
	return err
}

// printLogs prints log lines: as is, or one JSON object per line with
// --json.
func printLogs(w io.Writer, asJSON bool, lines []op.LogLine) error {
	for _, l := range lines {
		var err error
		if asJSON {
			err = writeLine(w, l)
		} else {
			_, err = io.WriteString(w, l.Line+"\n")
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func decodeSnapshot(method string, data json.RawMessage) (op.Snapshot, error) {
	var s op.Snapshot
	if err := json.Unmarshal(data, &s); err != nil {
		return op.Snapshot{}, rpc.Errorf(rpc.CodeInternal, "decoding %s: %v", method, err)
	}
	if !slices.Contains(op.States, s.State) {
		return op.Snapshot{}, rpc.Errorf(rpc.CodeInternal, "%s answered with an unknown state %q", method, s.State)
	}
	return s, nil
}

// printOp describes an op for people.
func printOp(w io.Writer, s op.Snapshot) error {
	state := string(s.State)
	if s.CancelRequested && s.State == op.Running {
		state += " (cancel requested)"
	}
	rows := [][2]string{
		{"Op ID", s.OpID},
		{"Kind", s.Kind},
		{"State", state},
		{"Started", s.StartedAt.Local().Format(time.RFC3339)},
	}
	if s.EndedAt != nil {
		rows = append(rows, [2]string{"Ended", fmt.Sprintf("%s (took %s)", s.EndedAt.Local().Format(time.RFC3339), s.EndedAt.Sub(s.StartedAt).Round(time.Millisecond))})
	}
	if p := s.Progress; p != nil {
		progress := p.Message
		if p.Percent != nil {
			progress = strings.TrimSpace(fmt.Sprintf("%s (%.0f%%)", progress, *p.Percent))
		}
		rows = append(rows, [2]string{"Progress", progress})
	}
	rows = append(rows, [2]string{"Log lines", fmt.Sprint(s.LogLines)})
	if s.Error != nil {
		rows = append(rows, [2]string{"Error", fmt.Sprintf("%s: %s", s.Error.Code, s.Error.Message)})
	}
	if len(s.Result) > 0 {
		rows = append(rows, [2]string{"Result", string(s.Result)})
	}
	_, err := io.WriteString(w, columns(rows))
	return err
}
