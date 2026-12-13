package op

import (
	"context"
	"fmt"
	"time"

	"github.com/jeremytondo/atelier/internal/rpc"
)

// Capability is op.*'s capability, which is always live.
const Capability = "op"

const (
	// defaultWait is how long op.wait waits without a timeout, and MaxWait
	// the longest it waits.
	defaultWait = 30 * time.Second
	MaxWait     = 24 * time.Hour
	// cancelGrace is how long op.cancel waits for the job to stop: long
	// enough for a program Exec runs to be killed.
	cancelGrace = execGrace + time.Second
)

// ListParams is op.list's params.
type ListParams struct {
	State State `json:"state,omitempty" doc:"Only ops in this state."`
}

// JSONSchema lists the same states as the CLI's --state flag.
func (ListParams) JSONSchema() *rpc.Schema {
	type fields ListParams
	s := rpc.SchemaFor[fields]()
	s.Properties["state"].Enum = StateNames()
	return s
}

// StateNames returns the wire names of the allowed op states.
func StateNames() []string {
	names := make([]string, len(States))
	for i, state := range States {
		names[i] = string(state)
	}
	return names
}

// List is op.list's result.
type List struct {
	Ops []Snapshot `json:"ops" doc:"Newest first, without their logs."`
}

// GetParams is op.get's params.
type GetParams struct {
	OpID        string `json:"op_id"`
	IncludeLogs bool   `json:"include_logs,omitempty" doc:"Include the op's most recent log lines."`
}

// WaitParams is op.wait's params.
type WaitParams struct {
	OpID    string `json:"op_id"`
	Timeout string `json:"timeout,omitempty" doc:"How long to wait, as a Go duration such as 90s or 15m. The default is 30s, the most 24h."`
}

// Waited is op.wait's result.
type Waited struct {
	Snapshot
	Done bool `json:"done" doc:"Whether the op has ended. false means the wait timed out and the op is still running; call op.wait again."`
}

// CancelParams is op.cancel's params.
type CancelParams struct {
	OpID string `json:"op_id"`
}

// eventNote documents op.event and op.log, which op.get and op.wait point
// at.
var eventNote = fmt.Sprintf(`Live progress: subscribe to op.event with events.subscribe over GET /ws (or run atelier events --topic op.event --json), and to op.log as well for the ops' log lines. Each is an "event" notification whose data is {"op_id", "kind", ...}. `+
	`On op.event, kind progress adds "message" and "percent" (0 to 100, when known), and kind done, always an op's last event, adds "state" and, as they apply, "result" and "error" with "code", "message" and optional "field". `+
	`On op.log, kind log adds "line_no", "stream" (stdout, stderr or info) and "line" (left out when empty); after a burst of %d, an op logs at most %d lines a second, and a program that writes faster is slowed to that pace.`, logBurst, time.Second/logEvery)

// Register adds op.list, op.get, op.wait and op.cancel, all needing
// Capability, to reg.
func Register(reg *rpc.Registry, e *Engine) {
	const exampleID = "op_01JE2Y5Q3M8V7K4N6R9T0W1X2Z"
	started := time.Date(2026, 12, 2, 15, 4, 5, 0, time.UTC)
	ended := started.Add(26 * time.Second)
	running := Snapshot{OpID: exampleID, Kind: "os.update", State: Running, StartedAt: started, LogLines: 12}
	succeeded := Snapshot{OpID: exampleID, Kind: "os.update", State: Succeeded, StartedAt: started, EndedAt: &ended, LogLines: 40,
		Result: []byte(`{"staged":"v0.9.3","reboot_required":true}`)}
	lifetime := fmt.Sprintf("Finished ops are kept for %s, at most %d of them; after that, op_id is not_found. Each op keeps its last %d log lines, fewer if they come to more than %d KiB.", keepFor, keepFinished, maxLogLines, maxLogBytes>>10)

	rpc.Register(reg, rpc.Spec{
		Name:    "op.list",
		Summary: "List the ops this server is running or has recently finished.",
		Description: "Ops are long-running jobs, such as os.update, that a method starts and returns at once with their op_id. " +
			"Use op.wait to wait for one, op.get to inspect it, and op.cancel to stop it.",
		Notes: []string{lifetime},
		Examples: []rpc.Example{
			{Title: "Every op", Params: ListParams{}, Result: List{Ops: []Snapshot{running}}},
			{Title: "Only running ops", Params: ListParams{State: Running}, Result: List{Ops: []Snapshot{running}}},
		},
		Safety:     rpc.ReadOnly,
		Capability: Capability,
	}, func(_ context.Context, p ListParams) (List, error) {
		return List{Ops: e.List(p.State)}, nil
	})

	rpc.Register(reg, rpc.Spec{
		Name:        "op.get",
		Summary:     "Describe an op: its state, progress, result or error, and optionally its log.",
		Description: "state is running until the op ends as succeeded (with result), failed (with error) or canceled. Failed or canceled ops can include a partial result.",
		Notes:       []string{eventNote, lifetime},
		Examples: []rpc.Example{
			{Title: "A finished op", Params: GetParams{OpID: exampleID}, Result: succeeded},
			{Title: "With its log", Params: GetParams{OpID: exampleID, IncludeLogs: true}},
		},
		Safety:     rpc.ReadOnly,
		Capability: Capability,
	}, func(_ context.Context, p GetParams) (Snapshot, error) {
		return e.Get(p.OpID, p.IncludeLogs)
	})

	rpc.Register(reg, rpc.Spec{
		Name:    "op.wait",
		Summary: "Wait for an op to end, up to a timeout, and describe it.",
		Description: "Returns as soon as the op ends, or when the timeout passes, with done saying which. " +
			"A wait that times out isn't an error: the op is still running, and you can wait again.",
		Notes: []string{
			"Your HTTP client's own timeout must be longer than the wait. atelier op wait <op_id> --for 15m does this for you, and exits 0 if the op succeeded.",
			eventNote,
			lifetime,
		},
		Examples: []rpc.Example{
			{Title: "Wait up to 15 minutes", Params: WaitParams{OpID: exampleID, Timeout: "15m"}, Result: Waited{Snapshot: succeeded, Done: true}},
			{Title: "Still running after 5 seconds", Params: WaitParams{OpID: exampleID, Timeout: "5s"}, Result: Waited{Snapshot: running}},
		},
		Safety:     rpc.ReadOnly,
		Capability: Capability,
	}, func(ctx context.Context, p WaitParams) (Waited, error) {
		timeout, err := waitTimeout(p)
		if err != nil {
			return Waited{}, err
		}
		s, err := e.Await(ctx, p.OpID, timeout)
		if err != nil {
			return Waited{}, err
		}
		return Waited{Snapshot: s, Done: s.Done()}, nil
	})

	rpc.Register(reg, rpc.Spec{
		Name:    "op.cancel",
		Summary: "Ask an op to stop.",
		Description: fmt.Sprintf("The job is told to stop, and the call waits up to %s for it to, then describes the op. "+
			"If it's still running then, cancel_requested is true; op.wait for it to end as canceled. "+
			"Canceling an op that has ended changes nothing.", cancelGrace),
		Notes: []string{"Some ops can't be stopped once they've started changing the system, such as os.* ops once bootc runs: canceling one fails with refused, and op.wait waits for it to end."},
		Examples: []rpc.Example{
			{Title: "Cancel", Params: CancelParams{OpID: exampleID}},
		},
		Safety:     rpc.Mutating,
		Capability: Capability,
	}, func(ctx context.Context, p CancelParams) (Snapshot, error) {
		return e.Cancel(ctx, p.OpID, cancelGrace)
	})
}

// waitTimeout is how long op.wait's params say to wait.
func waitTimeout(p WaitParams) (time.Duration, error) {
	if p.Timeout == "" {
		return defaultWait, nil
	}
	d, err := time.ParseDuration(p.Timeout)
	switch {
	case err != nil:
		return 0, rpc.Errorf(rpc.CodeBadRequest, "timeout %q must be a duration such as 90s or 15m", p.Timeout).WithField("timeout")
	case d < 0:
		return 0, rpc.NewError(rpc.CodeBadRequest, "the timeout can't be negative").WithField("timeout")
	case d > MaxWait:
		return 0, rpc.Errorf(rpc.CodeBadRequest, "the timeout can't be longer than %s; wait again after it", MaxWait).WithField("timeout")
	}
	return d, nil
}
