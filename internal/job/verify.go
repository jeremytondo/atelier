package job

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jeremytondo/atelier/internal/rpc"
)

// Verification records the identities needed to check an intended restart.
// The host identity is already on the enclosing job.
type Verification struct {
	VerifyBy         time.Time `json:"verify_by,omitzero" doc:"Deadline for observing the requested restart on this host."`
	PreviousVersion  string    `json:"previous_version,omitempty"`
	ExpectedVersion  string    `json:"expected_version,omitempty"`
	PreviousInstance string    `json:"previous_instance_id,omitempty"`
	Instance         string    `json:"instance_id,omitempty"`
	ManagedPID       int       `json:"managed_pid,omitempty"`
	PreviousBoot     string    `json:"previous_boot_id,omitempty"`
	Boot             string    `json:"boot_id,omitempty"`
	Deployment       bool      `json:"deployment_required,omitempty" doc:"Success requires the expected full image digest, not just a new boot."`
	ExpectedDigest   string    `json:"expected_digest,omitempty"`
	ObservedDigest   string    `json:"observed_digest,omitempty"`
	ExpectedChannel  string    `json:"expected_channel,omitempty"`
	ObservedChannel  string    `json:"observed_channel,omitempty"`
}

// ErrUnverified marks a job whose outcome is unknown.
var ErrUnverified = errors.New("job outcome could not be verified")

// Verifier reads the machine once at startup. It may fill in observations
// and return a safe result and a diagnostic. It must never repeat the action.
type Verifier func(context.Context, *Verification) (State, HistoricalResult, string)

func (e *Engine) RegisterVerifier(kind string, verify Verifier) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.verifiers == nil {
		e.verifiers = map[string]Verifier{}
	}
	e.verifiers[kind] = verify
}

// Expect persists the evidence before making the call that could stop this
// process. It never writes logs, progress or subprocess diagnostics.
func (o *Job) Expect(v Verification) error {
	e := o.e
	e.mu.Lock()
	defer e.mu.Unlock()
	o.mu.Lock()
	defer o.mu.Unlock()
	if e.ctx.Err() != nil {
		return errShuttingDown()
	}
	h := e.history
	if h == nil || h.lock == nil || h.records == nil {
		return UnavailableHistory()
	}
	s := h.records[o.ID()]
	s.Verification = &v
	if err := e.admit(s); err != nil {
		return rpc.NewError(rpc.CodeUnavailable, "cannot save verification evidence. The restart was withheld. Check the job result and current state for earlier changes")
	}
	o.snap.Verification = &v
	return nil
}

// Recovery may reconcile an interrupted job's owned resources at startup.
// It cannot repeat the original action or convert unknown into success.
// Called under the history lock, before serving requests.
type Recovery func(context.Context, Snapshot) HistoricalResult

func (e *Engine) RegisterRecovery(kind string, recover Recovery) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.recovery == nil {
		e.recovery = map[string]Recovery{}
	}
	e.recovery[kind] = recover
}
func (e *Engine) recoverJob(ctx context.Context, s *Snapshot) {
	s.unknown(e.now(), interruptedReason)
	if recover := e.recovery[s.Kind]; recover != nil {
		if result := recover(ctx, *s); result != nil {
			s.Result, _ = json.Marshal(result.HistoryResult())
		}
		return
	}
	verify := e.verifiers[s.Kind]
	if verify == nil || s.Verification == nil {
		return
	}
	if e.now().Sub(s.StartedAt) > e.keepFor {
		s.EndedAt = &s.StartedAt
		return
	}
	if !e.now().Before(s.Verification.VerifyBy) {
		s.Error.Message = "restart verification window expired. A later boot or process cannot establish the outcome"
		return
	}
	state, res, reason := verify(ctx, s.Verification)
	if res != nil {
		s.Result, _ = json.Marshal(res.HistoryResult())
	}
	s.EndedAt = new(e.now().UTC())
	switch state {
	case Succeeded:
		s.State, s.Error = Succeeded, nil
	case Failed:
		s.State, s.Error = Failed, &Error{Code: rpc.CodeUnavailable, Message: reason}
	default:
		s.Error.Message = reason
	}
}

const verificationTimeout = 10 * time.Second
