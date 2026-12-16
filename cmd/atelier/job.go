package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/fleet"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
)

const jobGetMethod = "job.get"

func newJobCmd(g *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use: "job", Short: "List, inspect, follow or cancel jobs on the selected server",
		Long: `Use the same --host target and job_id to check a change. Leaving a wait or
log view leaves the job alone. Cancel asks the job to stop. It may refuse
or finish first. Check result for partial effects even on failure.
Use --no-wait on a change to get its ID immediately. After a disconnect,
compare host_id with atelier status on that target. Check verification for
the boot or replacement server. If the first reply was lost, acceptance is
unknown. Inspect job list and service list, tools status or os status there.
Similar jobs or missing history cannot identify a request. Do not replay it.`,
		Example: `  atelier --host ws1 job list --state running
  atelier --host ws1 job wait job_01J... --timeout 15m --json
  atelier --host ws1 job logs job_01J... -f`,
		RunE: g.group,
	}
	reg := rpc.New(nil)
	job.Register(reg, nil)
	for _, def := range reg.StaticCatalog().Methods {
		m := methodCommand{Method: def, Result: g.showJob}
		switch def.Name {
		case "job.list":
			m.Result = g.listJobs
		case "job.wait":
			m.Detail = "Use the job_id on its original server. --request-timeout covers connection and reply overhead in addition to the requested wait. Exit codes\n" + jobExitTable(true)
			m.Dispatch = func(cmd *cobra.Command, params map[string]any, data json.RawMessage) error {
				id := params["job_id"].(string)
				p := job.WaitParams{JobID: id}
				if value, ok := params["timeout"].(string); ok {
					p.Timeout = &value
				}
				wait, err := p.Duration()
				if err != nil {
					return err
				}
				if err := g.checkMethod(cmd, m, params, data); err != nil {
					switch rpc.AsError(err).Data.Code {
					case rpc.CodeTimeout, rpc.CodeUnavailable:
						return g.waitError(job.Snapshot{JobID: id}, wait, err)
					}
					return err
				}
				return g.waitJob(cmd, id, wait)
			}
		case jobGetMethod, "job.cancel":
			m.Detail = def.Description
			if def.Name == jobGetMethod {
				m.Example = "  atelier job get job_01J --include-logs"
			}
		default:
			continue
		}
		cmd.AddCommand(m.command(g))
	}
	cmd.AddCommand(newJobLogsCmd(g), &cobra.Command{Use: "recover JOB_ID [--json]", Short: "Recheck saved target jobs on this coordinator without repeating changes", Args: cobra.ExactArgs(1), Annotations: map[string]string{rpcMethod: "job.recover"}, RunE: func(cmd *cobra.Command, args []string) error {
		if err := job.ValidateID(args[0]); err != nil {
			return err
		}
		params := map[string]any{"job_id": args[0]}
		raw, err := g.invoke(cmd, fleet.CommandMethods()["job.recover"], params)
		if err != nil {
			return err
		}
		return g.fleetRecover(cmd, params, raw)
	}})
	return cmd
}

func (g *globalFlags) listJobs(cmd *cobra.Command, _ map[string]any, raw json.RawMessage) error {
	var list job.List
	if json.Unmarshal(raw, &list) != nil || list.Jobs == nil {
		return rpc.NewError(rpc.CodeUnavailable, "invalid job.list reply")
	}
	for _, s := range list.Jobs {
		if s.HostID != g.hostID {
			return rpc.NewError(rpc.CodeRefused, "the job belongs to a different host")
		}
	}
	if g.json {
		return printJSON(cmd.OutOrStdout(), raw)
	}
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "JOB_ID\tKIND\tSTATE\tSTARTED")
	for _, s := range list.Jobs {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", terminalField(s.JobID), terminalField(s.Kind), terminalField(string(s.State)), s.StartedAt.Local().Format(time.RFC3339))
	}
	return tw.Flush()
}

func (g *globalFlags) showJob(cmd *cobra.Command, params map[string]any, raw json.RawMessage) error {
	s, err := decodeSnapshot(cmd.Name(), raw)
	if err != nil {
		return err
	}
	if s.HostID != g.hostID {
		return rpc.NewError(rpc.CodeRefused, "the job belongs to a different host")
	}
	if s.JobID != params["job_id"] {
		return rpc.NewError(rpc.CodeUnavailable, "the server returned a different job")
	}
	if g.json {
		return printJSON(cmd.OutOrStdout(), raw)
	}
	if err := g.printJob(cmd.OutOrStdout(), s); err != nil {
		return err
	}
	if params["include_logs"] == true {
		fmt.Fprintln(cmd.OutOrStdout())
		return printLogs(cmd.OutOrStdout(), false, s.Logs)
	}
	return nil
}

// readWait only accepts a consistent outcome for the requested operation.
// A standalone job wait has no starting snapshot to supply the kind.
func (g *globalFlags) readWait(cmd *cobra.Command, start job.Snapshot, wait time.Duration) (json.RawMessage, job.Snapshot, error) {
	raw, s, err := g.callSnapshot(cmd, wait, "job.wait", job.WaitParams{JobID: start.JobID, Timeout: new(wait.String())})
	if err != nil {
		return nil, job.Snapshot{}, err
	}
	var reply struct{ Done *bool }
	if json.Unmarshal(raw, &reply) != nil || reply.Done == nil || *reply.Done != s.Done() {
		return nil, job.Snapshot{}, rpc.NewError(rpc.CodeUnavailable, "job.wait returned an inconsistent outcome")
	}
	if s.JobID != start.JobID || s.Kind == "" || (start.Kind != "" && s.Kind != start.Kind) {
		return nil, job.Snapshot{}, rpc.NewError(rpc.CodeUnavailable, "the server returned a different job")
	}
	if s.HostID != g.hostID {
		return nil, job.Snapshot{}, rpc.NewError(rpc.CodeRefused, "the job belongs to a different host")
	}
	return raw, s, nil
}

// waitJob waits up to wait for job id to end, through job.wait, then prints the
// job and exits with the status for how it ended.
func (g *globalFlags) waitJob(cmd *cobra.Command, id string, wait time.Duration) error {
	result, s, err := g.checkedWait(cmd, job.Snapshot{JobID: id}, wait)
	if err != nil {
		return err
	}
	if err := g.printWait(cmd, result, s); err != nil {
		return err
	}
	return g.jobEnded(cmd, s, fmt.Sprintf("is still running after timeout %s", wait))
}

// jobExitTable lists jobExits for help, with the still-running exit if
// running.
func jobExitTable(running bool) string {
	var b strings.Builder
	for _, e := range jobExits {
		label := string(e.state)
		if e.state == job.Running {
			if !running {
				continue
			}
			label = "still running after timeout"
		}
		fmt.Fprintf(&b, "  %d  %s\n", e.exit, label)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// jobEnded exits with the status for how s ended, saying why on standard
// error unless --json. running says how a still-running job is described.
func (g *globalFlags) jobEnded(cmd *cobra.Command, s job.Snapshot, running string) error {
	code := jobExit(s.State)
	if code == 0 {
		return nil
	}
	if !g.json {
		why := running + " on " + terminalField(g.targetName()) + ". " + g.waitHint(s)
		switch s.State {
		case job.Failed, job.Unknown:
			why = string(s.State)
			if s.Error != nil {
				why += fmt.Sprintf(": %s: %s", terminalField(string(s.Error.Code)), terminalField(s.Error.Message))
			}
		case job.Canceled:
			why = "was canceled"
		}
		fmt.Fprintf(cmd.ErrOrStderr(), "atelier: job %s %s\n", terminalField(s.JobID), why)
	}
	return exitError{code}
}

func newJobLogsCmd(g *globalFlags) *cobra.Command {
	var follow bool
	cmd := &cobra.Command{
		Annotations: map[string]string{rpcMethod: jobGetMethod},
		Use:         "logs JOB_ID [--follow] [--json]",
		Short:       "Print a job's log, or follow it until the job ends",
		Long: `Prints the job's most recent log lines, as many as it keeps (see atelier api
describe job.get). With -f, it then prints each new line as it's logged, until
the job ends, and exits as job wait would:

` + jobExitTable(false) + `

Interrupting the viewer exits 7 and leaves the job running.

--json prints one JSON object per line (NDJSON), each flushed as it's written:
{"line_no", "time", "stream", "line"}. line_no counts the job's lines from 1;
stream is stdout, stderr or info.

--request-timeout bounds connecting and fetching the log, not following it.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := args[0]
			if strings.Contains(id, "=") {
				return rpc.NewError(rpc.CodeBadRequest, "pass JOB_ID directly. See atelier job logs --help")
			}
			if err := job.ValidateID(id); err != nil {
				return err
			}
			if err := g.checkRevision(cmd, jobGetMethod); err != nil {
				return g.logError(id, err)
			}
			if follow {
				_, err := g.followLogs(cmd, id, viewJob)
				return err
			}
			_, s, err := g.callSnapshot(cmd, 0, jobGetMethod, job.GetParams{JobID: id, IncludeLogs: true})
			if err == nil {
				if s.JobID != id || s.HostID != g.hostID {
					err = rpc.NewError(rpc.CodeRefused, "different job or host")
				} else if s.LogsUnavailable {
					err = missingLogs()
				}
			}
			if err != nil {
				return g.logError(id, err)
			}
			return printLogs(cmd.OutOrStdout(), g.json, s.Logs)
		},
	}
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "follow the log until the job ends")
	return cmd
}

type logMode int

const (
	viewJob logMode = iota
	serviceLogs
	waitForOS
)

// followLogs prints job id's log and then streams new lines until the job ends,
// then exits as job wait would, reporting whether it ended in ended.
func (g *globalFlags) followLogs(cmd *cobra.Command, id string, mode logMode) (ended bool, err error) {
	final, err := g.streamLogs(cmd, id, cmd.OutOrStdout(), mode)
	if final == nil {
		if mode == viewJob {
			if err == nil {
				err = context.Canceled
			}
			err = g.logError(id, err)
		}
		return false, err
	}
	if err == nil {
		err = g.jobEnded(cmd, *final, "")
	}
	return true, err
}

// A missing log says nothing about the job's outcome. Keep its identity
// and the original failure code so a caller can still inspect the result.
func (g *globalFlags) logError(id string, err error) *rpc.Error {
	if errors.Is(err, context.Canceled) {
		return g.waitError(job.Snapshot{JobID: id}, 0, err)
	}
	if errors.Is(err, io.EOF) {
		err = rpc.NewError(rpc.CodeUnavailable, "the server closed the stream")
	}
	cause := rpc.AsError(err)
	target := g.targetName()
	report := rpc.Errorf(cause.Data.Code, "cannot read logs for job %s on %s (%s).", id, target, cause.Message)
	if terminalField(id) == id && terminalField(target) == target {
		report.Message += " Check atelier " + g.selector() + " job get " + shellArg(id)
	}
	report.Data.JobID, report.Data.Target, report.Data.HostID = id, target, g.hostID
	return report
}

// streamLogs prints job id's log to out and then streams new lines until the
// job ends, returning how it ended in final, which is nil if it didn't. It
// subscribes before fetching the log, so no line falls between the two,
// and prints each line once, by its line_no.
func (g *globalFlags) streamLogs(cmd *cobra.Command, id string, out io.Writer, mode logMode) (final *job.Snapshot, err error) {
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	original := cmd.Context()
	cmd.SetContext(ctx)
	defer cmd.SetContext(original)
	bounded := *g
	if bounded.timeout == 0 || bounded.timeout > g.reconnectLimit() {
		bounded.timeout = g.reconnectLimit()
	}
	last := 0
	show := func(lines []job.LogLine) error {
		for _, l := range lines {
			if l.LineNo <= last {
				continue
			}
			if l.LineNo > last+1 {
				if g.json {
					if err := writeLine(cmd.ErrOrStderr(), map[string]any{"job_id": id, "gap_from": last + 1, "gap_to": l.LineNo - 1}); err != nil {
						return err
					}
				} else {
					fmt.Fprintf(cmd.ErrOrStderr(), "atelier: job %s has a gap in its log. Lines %d–%d unavailable.\n", terminalField(id), last+1, l.LineNo-1)
				}
			}
			if err := printLogs(out, g.json, []job.LogLine{l}); err != nil {
				return err
			}
			last = l.LineNo
		}
		return nil
	}
	var retry reconnect
	setupLimit := bounded.timeout
	for {
		bounded.timeout = setupLimit
		if !retry.until.IsZero() {
			if remaining := time.Until(retry.until); remaining <= 0 {
				return nil, rpc.NewError(rpc.CodeTimeout, "reconnecting to the job timed out")
			} else {
				bounded.timeout = min(remaining, setupLimit)
			}
		}
		var since time.Time
		var snapshot job.Snapshot
		err = bounded.follow(cmd, []string{job.LogTopic, job.Topic}, func(ctx context.Context, c *client.Client) (bool, error) {
			params, _ := json.Marshal(job.GetParams{JobID: id, IncludeLogs: true})
			result, err := c.Call(ctx, jobGetMethod, params)
			if err != nil {
				return false, err
			}
			s, err := decodeSnapshot(jobGetMethod, result)
			if err != nil {
				return false, err
			}
			if s.JobID != id || s.HostID != g.hostID {
				return false, rpc.NewError(rpc.CodeRefused, "different job or host")
			}
			if s.LogsUnavailable {
				if mode == waitForOS && s.Done() {
					fmt.Fprintln(cmd.ErrOrStderr(), "Job logs unavailable after restart.")
					final = &s
					return true, nil
				}
				return false, missingLogs()
			}
			if err := show(s.Logs); err != nil {
				return false, err
			}

			if !s.Done() {
				snapshot = s
				snapshot.Logs = nil
				since = time.Now()
				return false, nil
			}
			final = &s
			return true, nil
		}, func(ev rpc.Event) (bool, error) {
			var e job.Event
			if json.Unmarshal(ev.Data, &e) != nil || e.JobID != id {
				return false, nil
			}
			if e.JobKind != snapshot.Kind {
				return false, rpc.NewError(rpc.CodeUnavailable, "the event belongs to a different kind of job")
			}
			switch e.Kind {
			case job.EventLog:
				if e.LineNo <= last {
					return false, nil
				}

				// Duplicate lines after a resubscribe do not renew the budget.
				retry = reconnect{}
				return false, show([]job.LogLine{{LineNo: e.LineNo, Time: ev.Time, Stream: e.Stream, Line: e.Line}})
			case job.EventProgress:
				retry = reconnect{}
				snapshot.Progress = &job.Progress{Message: e.Message, Percent: e.Percent}
			case job.EventDone:
				snapshot.State, snapshot.Verification, snapshot.Result, snapshot.Error = e.State, e.Verification, e.Result, e.Error
				snapshot.EndedAt, snapshot.LogLines = &ev.Time, last
				final = &snapshot
				return true, nil
			}
			return false, nil
		})
		if final != nil || err == nil {
			return final, err
		}
		if err = retry.resume(cmd, g, ctx, jobGetMethod, since, err); err != nil {
			if ctx.Err() == context.Canceled && mode == serviceLogs {
				return nil, nil
			}
			return nil, err
		}
	}
}

// printLogs prints log lines: as is, or one JSON object per line with
// --json. On a terminal, control characters are escaped, so a line can't
// move the cursor, retitle the window or otherwise drive the terminal.
func printLogs(w io.Writer, asJSON bool, lines []job.LogLine) error {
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

// terminalField also escapes tabs so an untrusted value stays in one cell.
func terminalField(s string) string {
	return strings.ReplaceAll(escapeControls(s), "\t", `\x09`)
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
// a job's snapshot.
func (g *globalFlags) callSnapshot(cmd *cobra.Command, extra time.Duration, method string, params any) (json.RawMessage, job.Snapshot, error) {
	result, err := g.callWithin(cmd, extra, method, params)
	if err != nil {
		return nil, job.Snapshot{}, err
	}
	s, err := decodeSnapshot(method, result)
	return result, s, err
}

func decodeSnapshot(method string, data json.RawMessage) (job.Snapshot, error) {
	var s job.Snapshot
	if err := json.Unmarshal(data, &s); err != nil {
		return job.Snapshot{}, rpc.Errorf(rpc.CodeInternal, "decoding %s: %v", method, err)
	}
	if !slices.Contains(job.States, s.State) {
		return job.Snapshot{}, rpc.Errorf(rpc.CodeInternal, "%s answered with an unknown state %q", method, s.State)
	}
	return s, nil
}

// printJob describes a job for people.
func (g *globalFlags) printJob(w io.Writer, s job.Snapshot) error {
	state := string(s.State)
	if s.CancelRequested && s.State == job.Running {
		state += " (cancel requested)"
	}
	rows := [][2]string{
		{"Job ID", terminalField(s.JobID)},
		{"Host ID", terminalField(s.HostID)},
		{"Kind", terminalField(s.Kind)},
		{"State", state},
		{"Started", s.StartedAt.Local().Format(time.RFC3339)},
	}
	if s.Verification != nil {
		b, _ := json.Marshal(s.Verification)
		rows = append(rows, [2]string{"Verification", terminalField(string(b))})
	}
	if s.EndedAt != nil {
		ended := s.EndedAt.Local().Format(time.RFC3339)
		if s.State == job.Unknown {
			rows = append(rows, [2]string{"Recorded unknown", ended})
		} else {
			rows = append(rows, [2]string{"Ended", fmt.Sprintf("%s (took %s)", ended, s.EndedAt.Sub(s.StartedAt).Round(time.Millisecond))})
		}
	}
	if p := s.Progress; p != nil {
		progress := p.Message
		if p.Percent != nil {
			progress = strings.TrimSpace(fmt.Sprintf("%s (%.0f%%)", progress, *p.Percent))
		}
		rows = append(rows, [2]string{"Progress", terminalField(progress)})
	}
	if s.LogsUnavailable {
		rows = append(rows, [2]string{"Log lines", "unavailable after restart"})
	} else {
		rows = append(rows, [2]string{"Log lines", fmt.Sprint(s.LogLines)})
	}
	if s.Error != nil {
		rows = append(rows, [2]string{"Error", fmt.Sprintf("%s: %s", terminalField(string(s.Error.Code)), terminalField(s.Error.Message))})
	}
	if (s.Kind == "tools.confirm" || s.Kind == "fleet.tools.upgrade") && len(s.Result) > 0 {
		var u fleet.Upgrade
		if json.Unmarshal(s.Result, &u) != nil || u.Targets == nil {
			return rpc.NewError(rpc.CodeUnavailable, "invalid fleet result")
		}
		if _, err := io.WriteString(w, columns(rows)); err != nil {
			return err
		}
		g.printFleetOutcomes(w, u)
		return nil
	}
	if len(s.Result) > 0 {
		rows = append(rows, [2]string{"Result", terminalField(string(s.Result))})
	}
	_, err := io.WriteString(w, columns(rows))
	return err
}

func missingLogs() error {
	return rpc.NewError(rpc.CodeUnavailable, "logs are unavailable after restart")
}
