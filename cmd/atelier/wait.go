package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
)

// Bound each loss of contact independently of the overall wait. Once a
// change has been accepted the only retried calls are reads.
var reconnectLimit = 2 * time.Minute

type reconnect struct {
	until time.Time
	delay time.Duration
}

func (r *reconnect) retry(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	var link *client.ConnectionError
	e := rpc.AsError(err)
	if !errors.As(err, &link) && !errors.Is(err, io.EOF) && !(e.Data.Code == rpc.CodeUnavailable && e.Message == "the server is shutting down") {
		return false
	}
	if r.until.IsZero() {
		r.until = time.Now().Add(reconnectLimit)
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

func (g *globalFlags) checkedWait(cmd *cobra.Command, start job.Snapshot, wait time.Duration) (json.RawMessage, job.Snapshot, error) {
	end := time.Now().Add(wait)
	// Allow the final answer to arrive after the server's long poll expires,
	// even with --timeout 0. Never reset the original wait on reconnect.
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
		raw, s, err := g.readWait(cmd, start, max(0, time.Until(end)))
		if err == nil {
			return raw, s, nil
		}
		for {
			if !r.retry(reconnectCtx, err) {
				if ctx.Err() == context.Canceled {
					err = ctx.Err()
				}
				return nil, job.Snapshot{}, g.waitError(start, err)
			}
			probe, stop := context.WithDeadline(reconnectCtx, r.until)
			cmd.SetContext(probe)
			err = g.checkRevision(cmd, "job.wait")
			stop()
			cmd.SetContext(ctx)
			if err == nil {
				break
			}
		}
	}
}

func (g *globalFlags) waitError(start job.Snapshot, err error) *rpc.Error {
	target, check := g.targetName(), stateCheck(start.Kind)
	var report *rpc.Error
	if errors.Is(err, context.Canceled) {
		report = rpc.Errorf(rpc.CodeUnavailable, "interrupted wait for job %s on %s. The CLI left the job alone. Check atelier -S %s job wait job_id=%s or atelier -S %s %s", start.JobID, target, target, start.JobID, target, check)
	} else {
		e := rpc.AsError(err)
		report = rpc.Errorf(e.Data.Code, "lost job %s on %s (%s). The outcome is unknown. Check atelier -S %s job wait job_id=%s or atelier -S %s %s after reconnecting", start.JobID, target, e.Message, target, start.JobID, target, check)
	}
	report.Data.JobID, report.Data.Target, report.Data.HostID, report.Data.StateCheck = start.JobID, target, g.hostID, check
	return report
}

func (g *globalFlags) printWait(cmd *cobra.Command, raw json.RawMessage, s job.Snapshot) error {
	if s.Done() {
		return printJSON(cmd.OutOrStdout(), raw)
	}
	return printValue(cmd.OutOrStdout(), struct {
		job.Waited
		Target string `json:"target"`
	}{job.Waited{Snapshot: s}, g.targetName()})
}
