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
		RunE: g.group,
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
			if cmd.Flags().Changed("state") && state == "" {
				return rpc.NewError(rpc.CodeBadRequest, "--state must not be empty").WithField("state")
			}
			list, printed, err := callOrPrint[op.List](g, cmd, "op.list", op.ListParams{State: op.State(state)})
			if printed || err != nil {
				return err
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "OP_ID\tKIND\tSTATE\tSTARTED")
			for _, s := range list.Ops {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", s.OpID, s.Kind, s.State, s.StartedAt.Local().Format(time.RFC3339))
			}
			return tw.Flush()
		},
	}
	cmd.Flags().StringVar(&state, "state", "", "only ops in this `state`: "+strings.Join(op.StateNames(), ", "))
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
			s, printed, err := callOrPrint[op.Snapshot](g, cmd, "op.get", op.GetParams{OpID: args[0], IncludeLogs: logs})
			if printed || err != nil {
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
			s, printed, err := callOrPrint[op.Snapshot](g, cmd, "op.cancel", op.CancelParams{OpID: args[0]})
			if printed || err != nil {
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
			return g.waitOp(cmd, args[0], wait)
		},
	}
	cmd.Flags().DurationVar(&wait, "for", 10*time.Minute, "how long to wait for the op to end")
	return cmd
}

// checkedWait only accepts a consistent outcome for the requested operation.
// A standalone op wait has no starting snapshot to supply the kind.
func (g *globalFlags) checkedWait(cmd *cobra.Command, start op.Snapshot, wait time.Duration) (json.RawMessage, op.Snapshot, error) {
	raw, s, err := g.callSnapshot(cmd, wait, "op.wait", op.WaitParams{OpID: start.OpID, Timeout: wait.String()})
	if err != nil {
		return nil, op.Snapshot{}, err
	}
	var reply struct{ Done *bool }
	if json.Unmarshal(raw, &reply) != nil || reply.Done == nil || *reply.Done != s.Done() {
		return nil, op.Snapshot{}, rpc.NewError(rpc.CodeUnavailable, "op.wait returned an inconsistent outcome")
	}
	if s.OpID != start.OpID || s.Kind == "" || (start.Kind != "" && s.Kind != start.Kind) {
		return nil, op.Snapshot{}, rpc.NewError(rpc.CodeUnavailable, "the server returned a different op")
	}
	return raw, s, nil
}

// waitOp waits up to wait for op id to end, through op.wait, then prints the
// op as JSON and exits with the status for how it ended.
func (g *globalFlags) waitOp(cmd *cobra.Command, id string, wait time.Duration) error {
	result, s, err := g.checkedWait(cmd, op.Snapshot{OpID: id}, wait)
	if err != nil {
		return err
	}
	if err := printJSON(cmd.OutOrStdout(), result); err != nil {
		return err
	}
	return g.opEnded(cmd, s, fmt.Sprintf("is still running after --for %s", wait))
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
		Long: `Prints the op's most recent log lines, as many as it keeps (see atelier api
describe op.get). With -f, it then prints each new line as it's logged, until
the op ends, and exits as op wait would:

` + opExitTable(false) + `

--json prints one JSON object per line (NDJSON), each flushed as it's written:
{"line_no", "time", "stream", "line"}. line_no counts the op's lines from 1;
stream is stdout, stderr or info.

--timeout bounds connecting and fetching the log, not following it.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if follow {
				_, err := g.followLogs(cmd, args[0])
				return err
			}
			_, s, err := g.callSnapshot(cmd, 0, "op.get", op.GetParams{OpID: args[0], IncludeLogs: true})
			if err != nil {
				return err
			}
			return printLogs(cmd.OutOrStdout(), g.json, s.Logs)
		},
	}
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "follow the log until the op ends")
	return cmd
}

// followLogs prints op id's log and then streams new lines until the op ends,
// then exits as op wait would, reporting whether it ended in ended.
func (g *globalFlags) followLogs(cmd *cobra.Command, id string) (ended bool, err error) {
	final, err := g.streamLogs(cmd, id, cmd.OutOrStdout())
	if final == nil {
		return false, err
	}
	if err == nil {
		err = g.opEnded(cmd, *final, "")
	}
	return true, err
}

// streamLogs prints op id's log to out and then streams new lines until the
// op ends, returning how it ended in final, which is nil if it didn't. It
// subscribes before fetching the log, so no line falls between the two,
// and prints each line once, by its line_no.
func (g *globalFlags) streamLogs(cmd *cobra.Command, id string, out io.Writer) (final *op.Snapshot, err error) {
	show := func(lines []op.LogLine) error {
		return printLogs(out, g.json, lines)
	}
	var endpoint string
	last := 0
	err = g.follow(cmd, []string{op.LogTopic, op.Topic}, func(ctx context.Context, c *client.Client) (bool, error) {
		endpoint = c.Target().Endpoint
		params, _ := json.Marshal(op.GetParams{OpID: id, IncludeLogs: true})
		result, err := c.Call(ctx, "op.get", params)
		if err != nil {
			return false, err
		}
		s, err := decodeSnapshot("op.get", result)
		if err != nil {
			return false, err
		}
		if err := show(s.Logs); err != nil {
			return false, err
		}
		last = s.LogLines
		if !s.Done() {
			return false, nil
		}
		final = &s
		return true, nil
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
			return false, show([]op.LogLine{{LineNo: e.LineNo, Time: ev.Time, Stream: e.Stream, Line: e.Line}})
		case op.EventDone:
			final = &op.Snapshot{OpID: id, Kind: e.OpKind, State: e.State, Result: e.Result, Error: e.Error}
			return true, nil
		}
		return false, nil
	})
	if errors.Is(err, io.EOF) {
		return nil, rpc.Errorf(rpc.CodeUnavailable, "%s closed the event stream before op %s ended", endpoint, id)
	}
	return final, err
}

// printLogs prints log lines: as is, or one JSON object per line with
// --json. On a terminal, control characters are escaped, so a line can't
// move the cursor, retitle the window or otherwise drive the terminal.
func printLogs(w io.Writer, asJSON bool, lines []op.LogLine) error {
	escape := !asJSON && outputIsTerminal(w)
	for _, l := range lines {
		var err error
		switch {
		case asJSON:
			err = writeLine(w, l)
		case escape:
			_, err = io.WriteString(w, escapeControls(l.Line)+"\n")
		default:
			_, err = io.WriteString(w, l.Line+"\n")
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// escapeControls writes control characters in s, but tab, as \xNN.
func escapeControls(s string) string {
	isControl := func(r rune) bool { return r < ' ' && r != '\t' || r == 0x7f || r >= 0x80 && r <= 0x9f }
	if !strings.ContainsFunc(s, isControl) {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		if isControl(r) {
			fmt.Fprintf(&b, `\x%02x`, r)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// callSnapshot calls method, as callWithin does, and decodes its result,
// an op's snapshot.
func (g *globalFlags) callSnapshot(cmd *cobra.Command, extra time.Duration, method string, params any) (json.RawMessage, op.Snapshot, error) {
	result, err := g.callWithin(cmd, extra, method, params)
	if err != nil {
		return nil, op.Snapshot{}, err
	}
	s, err := decodeSnapshot(method, result)
	return result, s, err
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
