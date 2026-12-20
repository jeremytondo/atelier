package mactest

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"golang.org/x/sys/unix"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
)

type sessionRef struct {
	HostID    string `json:"host_id" doc:"Pinned Mac host_id from mac_test.start."`
	SessionID string `json:"session_id" doc:"Private job_id returned by mac_test.start."`
}
type actionParams struct {
	sessionRef
	Sequence int `json:"sequence" doc:"Exact result.session.next_sequence from job.get. Single use, shared by exec, capture and stop."`
}
type readParams struct {
	sessionRef
	File   string `json:"file" doc:"Exact name listed under result.session.screenshots or commands."`
	Offset int64  `json:"offset,omitempty" doc:"Byte offset, default zero."`
}
type chunk struct {
	Data []byte `json:"data" doc:"Standard base64 of up to 512 KiB. Advance offset by decoded bytes until size is reached."`
	Size int64  `json:"size"`
}

// Offer exactly one request at a time. The job worker alone touches the
// workspace. A disconnected RPC waiter cannot cancel or reissue its input.
type liveSession struct {
	actionParams
	owner       string
	screenshots int
	request     chan request
	done        <-chan struct{}
}
type request struct {
	discard bool
	payload []byte
	argc    int
	stop    bool
	reply   chan receipt
}

func (h *host) registerInteractive(s *server.Server) {
	ex := job.ExampleStart(run)
	ref := sessionRef{ex.HostID, ex.JobID}
	a := actionParams{ref, 1}
	rpc.Register(s.Registry(), rpc.Spec{
		Name: "mac_test.exec", Capability: "mac_test", Safety: rpc.Mutating, RequireRevision: true,
		Summary:     "Execute a single argv as the disposable guest user and return both streams and exit status.",
		Description: "Requires a ready session owned by this caller. One minute per command within the session deadline. Up to 128 actions plus stop. Keep credentials out of argv and scripts. Only use an ephemeral test key via stdin with discard_output for trusted noninteractive enrollment. A lost reply does not cancel the action. Inspect job.get and mac_test.read on this host. Never replay uncertain input. An unknown Tart outcome ends the session.",
		Examples:    []rpc.Example{{Title: "Read a native UI snapshot", Params: execParams{actionParams: a, Argv: []string{"/opt/homebrew/bin/peekaboo", "see", "--no-remote", "--json"}}}},
	}, func(ctx context.Context, p execParams) (receipt, error) {
		data, err := p.payload()
		if err != nil {
			return receipt{}, err
		}
		return h.submit(ctx, p.actionParams, request{payload: data, argc: len(p.Argv), discard: p.DiscardOutput})
	})
	rpc.Register(s.Registry(), rpc.Spec{
		Name: "mac_test.capture", Capability: "mac_test", Safety: rpc.Mutating, RequireRevision: true,
		Summary:     "Save a private guest desktop PNG. Read it with mac_test.read.",
		Description: "Up to 16 screenshots including the initial verified launch. A failed guest capture ends the session. Check job.get after a lost reply.",
		Examples:    []rpc.Example{{Title: "Save the current screen", Params: a}},
	}, func(ctx context.Context, p actionParams) (receipt, error) { return h.submit(ctx, p, request{}) })
	rpc.Register(s.Registry(), rpc.Spec{
		Name: "mac_test.stop", Capability: "mac_test", Safety: rpc.Mutating, RequireRevision: true,
		Summary:     "End a ready session. Check job.wait for teardown and result.clean.",
		Description: "Use job.cancel to interrupt startup or an in-flight action. Never repeat a lost input.",
		Examples:    []rpc.Example{{Title: "Finish testing", Params: a}},
	}, func(ctx context.Context, p actionParams) (receipt, error) {
		return h.submit(ctx, p, request{stop: true})
	})
	rpc.Register(s.Registry(), rpc.Spec{
		Name: "mac_test.read", Capability: "mac_test", Safety: rpc.ReadOnly,
		Summary:  "Read a private screenshot or command receipt during or after the session while job history exists.",
		Examples: []rpc.Example{{Title: "Inspect the initial screen", Params: readParams{sessionRef: ref, File: "guest-01.png"}}},
	}, func(ctx context.Context, p readParams) (chunk, error) { return h.read(ctx, s.Jobs(), p) })
}

func (h *host) submit(ctx context.Context, a actionParams, q request) (receipt, error) {
	h.admission.Lock()
	l := h.live
	if l == nil || l.actionParams != a || l.owner != owner(ctx) || ctx.Err() != nil {
		h.admission.Unlock()
		return receipt{}, rpc.NewError(rpc.CodeRefused, "verify host, owner, ready session and next_sequence with job.get")
	}
	if !q.stop && (l.Sequence > 128 || q.argc == 0 && l.screenshots >= 16) {
		h.admission.Unlock()
		return receipt{}, rpc.NewError(rpc.CodeRefused, "action or screenshot limit reached. Use mac_test.stop")
	}
	h.live = nil
	q.reply = make(chan receipt, 1)
	l.request <- q
	h.admission.Unlock()
	select {
	case r := <-q.reply:
		return r, nil
	case <-ctx.Done():
		return receipt{}, rpc.NewError(rpc.CodeUnavailable, "reply lost. Check job.get and never replay input")
	case <-l.done:
		select {
		case r := <-q.reply:
			return r, nil
		default:
			return receipt{}, rpc.NewError(rpc.CodeUnavailable, "session ended. Check job.get and never replay input")
		}
	}
}

// Publish readiness and the matching admission together. In particular,
// make the next sequence usable before returning a completed receipt.
func (w *workspace) offer(j *job.Job, r *result, done <-chan struct{}) (*liveSession, error) {
	s := r.Session
	l := &liveSession{
		actionParams: actionParams{sessionRef{w.id, j.ID()}, s.Next},
		owner:        s.Owner,
		screenshots:  len(s.Screenshots),
		request:      make(chan request, 1),
		done:         done,
	}
	w.admission.Lock()
	defer w.admission.Unlock()
	s.Ready = true
	if j.Checkpoint(*r) != nil {
		return nil, checkpointFailure(r)
	}
	w.live = l
	return l, nil
}

func (p *plan) interact(ctx context.Context, w *workspace, r *result, j *job.Job) error {
	s := r.Session
	done := make(chan struct{})
	defer func() {
		w.admission.Lock()
		w.live = nil
		w.admission.Unlock()
		if s.Ready {
			// Idle interruption. Withdraw readiness while Tart shuts down.
			s.Ready = false
			_ = j.Checkpoint(*r)
		}
		close(done)
	}()
	s.Next = 1
	j.Progress("interactive", nil)
	l, err := w.offer(j, r, done)
	if err != nil {
		return err
	}
	for {
		var q request
		select {
		case <-ctx.Done():
			return ctx.Err()
		case q = <-l.request:
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.Ready = false
		if q.stop {
			s.Last = &actionStatus{Sequence: s.Next, Outcome: "stopping"}
			if j.Checkpoint(*r) != nil {
				return checkpointFailure(r)
			}
			q.reply <- receipt{Sequence: s.Next, Outcome: "stopping"}
			return nil
		}
		s.Last = &actionStatus{Sequence: s.Next, Outcome: "pending"}
		s.Next++
		if j.Checkpoint(*r) != nil {
			s.Last.Outcome = "transport_error" // No guest input was sent.
			return checkpointFailure(r)
		}
		reply, err := p.perform(ctx, w, r, q)
		s.Last.Outcome, s.Last.File = reply.Outcome, reply.File
		if err == nil {
			err = ctx.Err()
			if err == nil && reply.Outcome == "unknown" {
				r.Failed = "guest_transport"
				err = rpc.NewError(rpc.CodeUnavailable, "guest session interrupted. Do not replay input")
			}
		}
		if err != nil {
			// Record the final receipt before teardown, without offering another action.
			if j.Checkpoint(*r) != nil {
				return checkpointFailure(r)
			}
			// Keep a failed capture an RPC error. Its checkpoint tells the
			// caller the outcome without advertising an incomplete PNG.
			if q.argc != 0 || reply.Outcome == "captured" {
				q.reply <- reply
			}
			return err
		}
		l, err = w.offer(j, r, done)
		if err != nil {
			return err
		}
		q.reply <- reply
	}
}

func (p *plan) perform(ctx context.Context, w *workspace, r *result, q request) (receipt, error) {
	s := r.Session
	seq := s.Last.Sequence
	if q.argc == 0 {
		if !p.capture(ctx, w, s) {
			reply := receipt{Sequence: seq, Outcome: "unknown"}
			if err := ctx.Err(); err != nil {
				return reply, err
			}
			r.Failed = "capture"
			return reply, guestFailure(r.Failed)
		}
		return receipt{Sequence: seq, Outcome: "captured", File: s.Screenshots[len(s.Screenshots)-1]}, nil
	}
	reply := w.dispatch(ctx, q.payload, q.argc, q.discard)
	reply.Sequence = seq
	reply.File = fmt.Sprintf("command-%03d.json", seq)
	if !saveJSON(p.evidence, reply.File, reply) {
		reply.File = ""
		r.Failed = "export_command"
		return reply, rpc.NewError(rpc.CodeUnavailable, "could not save private command result. Do not replay")
	}
	s.Commands = append(s.Commands, reply.File)
	return reply, nil
}

func checkpointFailure(r *result) error {
	r.Failed = "checkpoint"
	return rpc.NewError(rpc.CodeUnavailable, "could not record session state. Never replay input")
}

// Only serve files published in this owner's checkpoint. Keep each reply
// below the fleet relay limit even after base64 encoding.
func (h *host) read(ctx context.Context, e *job.Engine, p readParams) (chunk, error) {
	snap, err := e.Get(p.SessionID, false)
	var r result
	if err != nil || !sessionKind(snap.Kind) || p.HostID != h.id || snap.HostID != h.id ||
		json.Unmarshal(snap.Result, &r) != nil || r.Session == nil || r.Session.Owner == "" || r.Session.Owner != owner(ctx) ||
		!localName.MatchString(p.File) || !localName.MatchString(p.SessionID) ||
		!slices.Contains(r.Session.Screenshots, p.File) && !slices.Contains(r.Session.Commands, p.File) {
		return chunk{}, rpc.NewError(rpc.CodeRefused, "verify the host, session owner and evidence name with job.get")
	}
	unavailable := rpc.NewError(rpc.CodeUnavailable, "private evidence unavailable")
	path := filepath.Join(h.home, "atelier-mac-test/evidence", p.SessionID)
	if !h.privateDirs(unix.R_OK|unix.X_OK, "", "evidence", filepath.Join("evidence", p.SessionID)) {
		return chunk{}, unavailable
	}
	dir, err := os.OpenRoot(path)
	if err != nil {
		return chunk{}, unavailable
	}
	defer dir.Close()
	f, err := openMember(dir, p.File)
	if err != nil {
		return chunk{}, unavailable
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Mode().Perm() != 0600 || info.Size() > 8<<20 || p.Offset < 0 || p.Offset >= info.Size() {
		return chunk{}, unavailable
	}
	data := make([]byte, min(512<<10, info.Size()-p.Offset))
	if _, err := f.ReadAt(data, p.Offset); err != nil || !sameDir(dir) || !sameMember(dir, p.File, f) {
		return chunk{}, unavailable
	}
	return chunk{data, info.Size()}, nil
}
