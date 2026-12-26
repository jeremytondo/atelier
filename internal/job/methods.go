package job

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jeremytondo/atelier/internal/rpc"
)

// Capability is job.*'s capability, which is always live.
const Capability = "job"

const (
	// defaultWait is how long job.wait waits without a timeout, and MaxWait
	// the longest it waits.
	defaultWait = 30 * time.Second
	MaxWait     = 24 * time.Hour
	// cancelGrace is how long job.cancel waits for the job to stop: long
	// enough for a program Exec runs to be killed.
	cancelGrace = execGrace + time.Second
)

// ListParams is job.list's params.
type ListParams struct {
	State State `json:"state,omitempty" doc:"Only jobs in this state."`
}

// JSONSchema lists the same states as the CLI's state parameter.
func (ListParams) JSONSchema() *rpc.Schema {
	type fields ListParams
	s := rpc.SchemaFor[fields]()
	s.Properties["state"].Enum = StateNames()
	return s
}

// StateNames returns the wire names of the allowed job states.
func StateNames() []string {
	names := make([]string, len(States))
	for i, state := range States {
		names[i] = string(state)
	}
	return names
}

// List is job.list's result.
type List struct {
	Jobs []Snapshot `json:"jobs" doc:"Newest first, without their logs."`
}

// GetParams is job.get's params.
type GetParams struct {
	JobID       string `json:"job_id" doc:"ID of the job on the selected server."`
	IncludeLogs bool   `json:"include_logs,omitempty" doc:"Include the job's most recent log lines."`
}

// WaitParams is job.wait's params.
type WaitParams struct {
	JobID   string  `json:"job_id" doc:"ID of the job on the selected server."`
	Timeout *string `json:"timeout,omitempty"`
}

// JSONSchema shares the limits enforced by Duration with discovery and CLI help.
func (WaitParams) JSONSchema() *rpc.Schema {
	type fields WaitParams
	s := rpc.SchemaFor[fields]()
	s.Properties["timeout"].Description = fmt.Sprintf("How long to wait, as a Go duration such as 90s or 15m. The default is %s, the most %gh. Use 0s to check once.", defaultWait, MaxWait.Hours())
	return s
}

// Waited is job.wait's result.
type Waited struct {
	Snapshot
	Done bool `json:"done" doc:"Whether the job has ended. false means the wait timed out and the job is still running; call job.wait again."`
}

// CancelParams is job.cancel's params.
type CancelParams struct {
	JobID string `json:"job_id" doc:"ID of the job on the selected server."`
}

// eventNote documents job.event and job.log, which job.get and job.wait point
// at.
var eventNote = fmt.Sprintf(`Live progress: subscribe to job.event with events.subscribe over GET /ws (or run atelier events --topic job.event --json), and to job.log as well for the jobs' log lines. Caller-restricted jobs use job.private.event and job.private.log on a direct subscription by their owner. Each is an "event" notification whose data is {"job_id", "kind", ...}. `+
	`On job.event, kind progress adds "message" and "percent" (0 to 100, when known), and kind done, always a job's last event, adds "state" and, as they apply, "result" and "error" with "code", "message" and optional "field". `+
	`On job.log, kind log adds "line_no", "stream" (stdout, stderr or info) and "line" (left out when empty); after a burst of %d, a job logs at most %d lines a second, and a program that writes faster is slowed to that pace.`, logBurst, time.Second/logEvery)

// ExampleStart keeps discovery examples consistent with ValidAcceptance.
func ExampleStart(kind string) Snapshot {
	return Snapshot{
		HostID: "4362a220-5d8e-4b6a-9f0e-0c1d2e3f4a5b",
		JobID:  "job_01JE2Y5Q3M8V7K4N6R9T0W1X2Z",
		Kind:   kind, State: Running, StartedAt: time.Date(2026, 12, 2, 15, 4, 5, 0, time.UTC),
	}
}

// Register adds job.list, job.get, job.wait and job.cancel, all needing
// Capability, to reg.
func Register(reg *rpc.Registry, e *Engine) {
	running := ExampleStart("os.update")
	running.LogLines = 12
	exampleID := running.JobID
	ended := running.StartedAt.Add(26 * time.Second)
	succeeded := running
	succeeded.State, succeeded.EndedAt, succeeded.LogLines = Succeeded, &ended, 40
	succeeded.Result = []byte(`{"channel":"stable","booted":"v0.9.2","staged":"v0.9.3","reboot_required":true,"rebooting":false}`)
	lifetime := fmt.Sprintf("Finished jobs are kept for %s, at most %d of them; after that, job_id is not_found. Logs and progress are memory only. After restart logs_unavailable is true. Service logs are never saved. Each job keeps its last %d log lines, fewer if they come to more than %d KiB.", keepFor, keepFinished, maxLogLines, maxLogBytes>>10)

	rpc.Register(reg, rpc.Spec{
		Name:    "job.list",
		Summary: "List the jobs this server is running or has recently finished.",
		Description: "Methods such as os.update return a job_id on acceptance. " +
			"Use job.wait to wait for one, job.get to inspect it, and job.cancel to stop it.",
		Notes: []string{lifetime},
		Examples: []rpc.Example{
			{Title: "Every job", Params: ListParams{}, Result: List{Jobs: []Snapshot{running}}},
			{Title: "Only running jobs", Params: ListParams{State: Running}, Result: List{Jobs: []Snapshot{running}}},
		},
		Safety:     rpc.ReadOnly,
		Capability: Capability,
	}, func(ctx context.Context, p ListParams) (List, error) {
		jobs := e.List(p.State)
		if jobs == nil {
			return List{}, UnavailableHistory()
		}
		jobs = slices.DeleteFunc(jobs, func(s Snapshot) bool { return !e.Visible(ctx, s.Kind, s.Result) })
		return List{Jobs: jobs}, nil
	})

	rpc.Register(reg, rpc.Spec{
		Name:        "job.get",
		Summary:     "Describe a job: its state, progress, result or error, and optionally its log.",
		Description: "state is running until the job ends as succeeded (with result), failed (with error), canceled or unknown (with a reason). Failed or canceled jobs can include a partial result.",
		Notes:       []string{eventNote, lifetime},
		Examples: []rpc.Example{
			{Title: "A finished job", Params: GetParams{JobID: exampleID}, Result: succeeded},
			{Title: "With its log", Params: GetParams{JobID: exampleID, IncludeLogs: true}},
		},
		Safety:     rpc.ReadOnly,
		Capability: Capability,
	}, func(ctx context.Context, p GetParams) (Snapshot, error) {
		return e.authorized(ctx, p.JobID, p.IncludeLogs)
	})

	rpc.Register(reg, rpc.Spec{
		Name:    "job.wait",
		Summary: "Wait for a job to end, up to a timeout, and describe it.",
		Description: "Returns as soon as the job ends, or when the timeout passes, with done saying which. " +
			"A wait that times out isn't an error: the job is still running, and you can wait again.",
		Notes: []string{
			"Your HTTP client's own timeout must be longer than the wait. atelier job wait <job_id> --timeout 15m does this for you, and exits 0 if the job succeeded.",
			eventNote,
			lifetime,
		},
		Examples: []rpc.Example{
			{Title: "Wait up to 15 minutes", Params: WaitParams{JobID: exampleID, Timeout: new("15m")}, Result: Waited{Snapshot: succeeded, Done: true}},
			{Title: "Still running after 5 seconds", Params: WaitParams{JobID: exampleID, Timeout: new("5s")}, Result: Waited{Snapshot: running}},
		},
		Safety:     rpc.ReadOnly,
		Capability: Capability,
	}, func(ctx context.Context, p WaitParams) (Waited, error) {
		timeout, err := p.Duration()
		if err != nil {
			return Waited{}, err
		}
		s, err := e.authorized(ctx, p.JobID, false)
		if err != nil {
			return Waited{}, err
		}
		if !s.Done() && timeout > 0 {
			s, err = e.Await(ctx, p.JobID, timeout)
			if err != nil {
				return Waited{}, err
			}
		}
		return Waited{Snapshot: s, Done: s.Done()}, nil
	})

	rpc.Register(reg, rpc.Spec{
		Name:    "job.cancel",
		Summary: "Ask a job to stop.",
		Description: fmt.Sprintf("The job is told to stop, and the call waits up to %s for it to, then describes the job. "+
			"If it's still running, cancel_requested is true. Use job.wait to check the outcome. Only state=canceled confirms cancellation. "+
			"Canceling a job that has ended changes nothing.", cancelGrace),
		Notes: []string{"Some jobs can't be stopped once they've started changing the system, such as os.* jobs once bootc runs: canceling one fails with refused, and job.wait waits for it to end."},
		Examples: []rpc.Example{
			{Title: "Cancel", Params: CancelParams{JobID: exampleID}},
		},
		Safety:     rpc.Mutating,
		Capability: Capability,
	}, func(ctx context.Context, p CancelParams) (Snapshot, error) {
		snap, err := e.authorized(ctx, p.JobID, false)
		if err != nil {
			return Snapshot{}, err
		}
		// A peer can observe sanitized job events but cannot control a
		// local Mac test job through the generic cancellation method.
		if snap.Kind == "mac_test.validate" || snap.Kind == "mac_test.pull" || snap.Kind == "mac_test.attend" {
			if doc, ok := reg.Describe(ctx, snap.Kind); !ok || doc.UnavailableReason == "local_only" {
				return Snapshot{}, rpc.NewError(rpc.CodeRefused, "only a local caller can cancel a Mac test job")
			}
		}
		return e.Cancel(ctx, p.JobID, cancelGrace)
	})
}

// Duration applies the same default and limits to CLI and RPC waits.
func (p WaitParams) Duration() (time.Duration, error) {
	if p.Timeout == nil {
		return defaultWait, nil
	}
	d, err := time.ParseDuration(*p.Timeout)
	switch {
	case err != nil:
		return 0, rpc.Errorf(rpc.CodeBadRequest, "timeout %q must be a duration such as 90s or 15m", *p.Timeout).WithField("timeout")
	case d < 0:
		return 0, rpc.NewError(rpc.CodeBadRequest, "the timeout can't be negative").WithField("timeout")
	case d > MaxWait:
		return 0, rpc.Errorf(rpc.CodeBadRequest, "the timeout can't be longer than %s; wait again after it", MaxWait).WithField("timeout")
	}
	return d, nil
}

// StartsChange identifies the built-in mutations whose acceptance contract
// changed in revision 8, including when called through a generic relay.
func StartsChange(method string) bool {
	switch method {
	case "atelier.update", "service.restart", "service.repair", "os.update", "os.switch", "os.rollback", "os.reboot", "tools.update", "tools.confirm", "transfer.start", "mac_test.validate", "mac_test.pull", "mac_test.attend", "mac_test.run", "mac_test.start", "vm.create", "vm.start", "vm.stop", "vm.save":
		return true
	}
	return false
}

// StateCheck is the CLI read that helps investigate a change.
func StateCheck(method string) string {
	switch {
	case strings.HasPrefix(method, "os."):
		return "os status"
	case method == "atelier.update":
		return "version"
	case method == "mac_test.run" || method == "mac_test.start":
		return "job list"
	case method == "mac_test.validate" || method == "mac_test.pull" || method == "mac_test.attend":
		return "api call mac_test.status"
	case strings.HasPrefix(method, "vm."):
		return "api call vm.list"
	case method == "tools.confirm":
		return "tools compare"
	case method == "tools.update":
		return "tools status"
	case strings.HasPrefix(method, "service."):
		return "service list"
	}
	return "status"
}

// ValidAcceptance checks a change's initial reply. Only a client behind
// a relay may not have an independent host identity to check it against.
func ValidAcceptance(raw json.RawMessage, method, hostID string) bool {
	var s Snapshot
	return json.Unmarshal(raw, &s) == nil && s.JobID != "" && s.Kind == method && s.State == Running && s.HostID != "" && (hostID == "" || s.HostID == hostID)
}

// RegisterStart advertises the optional terminal result of an asynchronous
// method. Its actual reply is the running snapshot, before that result exists.
func RegisterStart[R, P any](reg *rpc.Registry, spec rpc.Spec, start rpc.Handler[P, Snapshot]) {
	spec.RequireRevision = StartsChange(spec.Name)
	rpc.Register(reg, spec, func(ctx context.Context, p P) (accepted[R], error) {
		s, err := start(ctx, p)
		return accepted[R](s), err
	})
}

type accepted[R any] Snapshot

func (accepted[R]) JSONSchema() *rpc.Schema {
	s := rpc.SchemaFor[Snapshot]()
	s.Properties["result"] = rpc.SchemaFor[R]()
	return s
}

// Access checks an immutable ownership binding in the initial and final
// result. It runs during event publication too and must not block.
type Access func(context.Context, json.RawMessage) bool

func (e *Engine) Restrict(kind string, allowed Access) { e.access.Store(kind, allowed) }

// Private marks jobs whose identity and events must stay out of public reports.
func (e *Engine) Private(kind string) bool {
	_, ok := e.access.Load(kind)
	return ok
}

func (e *Engine) Visible(ctx context.Context, kind string, result json.RawMessage) bool {
	f, ok := e.access.Load(kind)
	return !ok || f.(Access)(ctx, result)
}

func privateJob() error { return rpc.NewError(rpc.CodeRefused, "job belongs to another caller") }

func (e *Engine) authorized(ctx context.Context, id string, logs bool) (Snapshot, error) {
	s, err := e.Get(id, logs)
	if err == nil && !e.Visible(ctx, s.Kind, s.Result) {
		return Snapshot{}, privateJob()
	}
	return s, err
}
