package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
)

// Bound each loss of contact independently of the overall wait. Once a
// change has been accepted the only retried calls are reads.
var (
	reconnectLimit       = 2 * time.Minute
	rebootReconnectLimit = 15 * time.Minute
)

func (g *globalFlags) reconnectLimit() time.Duration {
	if g.expectReboot {
		return rebootReconnectLimit
	}
	return reconnectLimit
}

type reconnect struct {
	until time.Time
	delay time.Duration
}

func (r *reconnect) retry(ctx context.Context, err error, limit time.Duration) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	var link *client.ConnectionError
	e := rpc.AsError(err)
	if !errors.As(err, &link) && !errors.Is(err, io.EOF) && !(e.Data.Code == rpc.CodeUnavailable && e.Message == "the server is shutting down") {
		return false
	}
	if r.until.IsZero() {
		r.until = time.Now().Add(limit)
		r.delay = 100 * time.Millisecond
	}
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(r.until) {
		r.until = deadline
	}
	if time.Until(r.until) <= r.delay {
		return false
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(r.delay):
		r.delay = min(2*r.delay, 2*time.Second)
		return true
	}
}

// resume checks the original target before retrying a read. A successful
// status probe alone cannot renew the budget for a flapping read. A stable
// long poll or subscription can precede a separate outage on the same job.
func (r *reconnect) resume(cmd *cobra.Command, g *globalFlags, ctx context.Context, method string, since time.Time, err error) error {
	limit := g.reconnectLimit()
	if !since.IsZero() && time.Since(since) >= min(5*time.Second, limit/2) {
		*r = reconnect{}
	}
	original := cmd.Context()
	for r.retry(ctx, err, limit) {
		probe, stop := context.WithDeadline(ctx, r.until)
		cmd.SetContext(probe)
		err = g.checkRevision(cmd, method)
		cmd.SetContext(original)
		stop()
		if err == nil {
			return nil
		}
	}
	if original.Err() != nil {
		return original.Err()
	}
	return err
}

func (g *globalFlags) checkedWait(cmd *cobra.Command, start job.Snapshot, wait time.Duration) (json.RawMessage, job.Snapshot, error) {
	end := time.Now().Add(wait)
	// Allow the final answer to arrive after the server's long poll expires,
	// even with --request-timeout 0. Never reset the original wait on reconnect.
	extra := g.timeout
	if extra <= 0 {
		extra = min(defaultTimeout, max(250*time.Millisecond, wait))
	}
	ctx, cancel := context.WithDeadline(cmd.Context(), end.Add(extra))
	defer cancel()
	original := cmd.Context()
	cmd.SetContext(ctx)
	defer cmd.SetContext(original)
	reconnectCtx, stopReconnect := context.WithDeadline(ctx, end)
	defer stopReconnect()
	var r reconnect
	for {
		reader := *g
		if !r.until.IsZero() {
			remaining := time.Until(r.until)
			if remaining <= 0 {
				return nil, job.Snapshot{}, g.waitError(start, wait, rpc.NewError(rpc.CodeTimeout, "reconnecting to the job timed out"))
			}
			if reader.timeout == 0 || reader.timeout > remaining {
				reader.timeout = remaining
			}
		}
		since := time.Now()
		raw, s, err := reader.readWait(cmd, start, max(0, time.Until(end)))
		if err == nil {
			return raw, s, nil
		}
		// A slow failed dial is still the same outage.
		var lost *client.LostReply
		if !errors.As(err, &lost) && rpc.AsError(err).Message != "the server is shutting down" {
			since = time.Time{}
		}
		if err = r.resume(cmd, g, reconnectCtx, "job.wait", since, err); err != nil {
			return nil, job.Snapshot{}, g.waitError(start, wait, err)
		}
	}
}

// Use the change command's deadline when the job kind is known.
func (g *globalFlags) waitHint(s job.Snapshot) string {
	target := g.targetName()
	if terminalField(s.JobID) != s.JobID || terminalField(target) != target {
		return "Check the original server and job ID with --json before waiting."
	}
	hint := "Check atelier " + g.selector() + " job wait " + shellArg(s.JobID)
	var wait time.Duration
	switch s.Kind {
	case "service.update", "atelier.update":
		wait = updateWait
	case "service.restart":
		wait = restartWait
	case "service.repair":
		wait = repairWait
	case "tools.update", "mise.upgrade":
		wait = toolsWait
	case "os.reboot":
		wait = rebootWait
	case "transfer.start":
		wait = job.MaxWait
	case "tools.confirm", "fleet.tools.upgrade":
		wait = fleetUpgradeWait
	case "os.update", "os.rollback", "os.switch":
		wait = osWait
	default:
		return hint
	}
	return hint + waitTimeout(wait)
}

func waitTimeout(wait time.Duration) string {
	if wait%time.Hour == 0 {
		return fmt.Sprintf(" --timeout %dh", wait/time.Hour)
	}
	if wait%time.Minute == 0 {
		return fmt.Sprintf(" --timeout %dm", wait/time.Minute)
	}
	return " --timeout " + wait.String()
}

func (g *globalFlags) waitError(start job.Snapshot, wait time.Duration, err error) *rpc.Error {
	if errors.Is(err, io.EOF) {
		err = rpc.NewError(rpc.CodeUnavailable, "the server closed the stream")
	}
	target, check := g.targetName(), job.StateCheck(start.Kind)
	hint := g.waitHint(start)
	if terminalField(target) == target && terminalField(start.JobID) == start.JobID {
		if start.Kind == "" && wait > 0 {
			hint += waitTimeout(wait)
		}
		hint += " or atelier " + g.selector() + " " + check
	}
	var report *rpc.Error
	if errors.Is(err, context.Canceled) {
		report = rpc.Errorf(rpc.CodeUnavailable, "interrupted wait for job %s on %s. The CLI left the job alone. %s", start.JobID, target, hint)
	} else {
		e := rpc.AsError(err)
		report = rpc.Errorf(e.Data.Code, "lost job %s on %s (%s). The outcome is unknown. %s", start.JobID, target, e.Message, hint)
	}
	report.Data.JobID, report.Data.Target, report.Data.HostID, report.Data.StateCheck = start.JobID, target, g.hostID, check
	return report
}

func (g *globalFlags) printWait(cmd *cobra.Command, raw json.RawMessage, s job.Snapshot) error {
	if g.json {
		return printJSON(cmd.OutOrStdout(), raw)
	}
	return g.printJob(cmd.OutOrStdout(), s)
}
