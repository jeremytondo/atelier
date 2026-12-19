package fleet

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/fanout"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/miseapi"
	"github.com/jeremytondo/atelier/internal/rpc"
)

const upgradeMethod = "tools.confirm"

type Preview struct {
	PreviewID string    `json:"preview_id"`
	ExpiresAt time.Time `json:"expires_at"`
	Targets   []Target  `json:"targets"`
}

type Target struct {
	ListEntry
	local    bool   // explicit @self or the local fallback in @all, bound by Atelier ID
	Tools    []Tool `json:"tools"`
	Eligible bool   `json:"eligible" doc:"Eligible at preview time. Never promoted during confirmation."`
	Reason   string `json:"reason,omitempty"`
}

type Confirm struct {
	Confirm string `json:"preview_id" doc:"The exact preview_id returned by tools.preview on this coordinator. One use, within ten minutes."`
}

func (p Confirm) Validate() error {
	if p.Confirm == "" {
		return rpc.NewError(rpc.CodeBadRequest, "confirm requires the preview_id from tools.preview").WithField("preview_id")
	}
	return nil
}

type Outcome struct {
	Target
	State  string          `json:"state" doc:"unsent, skipped, unchanged, acceptance_unknown, accepted, wait_interrupted, succeeded, failed, canceled or unknown."`
	JobID  string          `json:"job_id,omitempty" doc:"Confirmed tools.update job on this original host only. Verify host_id before using job.get."`
	Result *miseapi.Result `json:"result,omitempty" doc:"Observed target effects, including partial effects on failure."`
}

type Upgrade struct {
	PreviewID string    `json:"preview_id"`
	Targets   []Outcome `json:"targets"`
}

// State summarizes the target records for both completion and recovery.
// An unresolved target takes precedence over known failures or skips.
func (u Upgrade) State() job.State {
	state := job.Succeeded
	for _, t := range u.Targets {
		switch t.State {
		case "succeeded", "unchanged":
		case "unknown", "wait_interrupted", "acceptance_unknown", "accepted":
			return job.Unknown
		default:
			state = job.Failed
		}
	}
	return state
}

// Targets have already dropped diagnostics and subprocess output.
func (u Upgrade) HistoryResult() any { return u }

type previewStore struct {
	mu      sync.Mutex
	pending map[string]Preview
}

func (s *previewStore) remember(p Preview) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending == nil {
		s.pending = map[string]Preview{}
	}
	var oldest Preview
	for id, item := range s.pending {
		if time.Now().After(item.ExpiresAt) {
			delete(s.pending, id)
			continue
		}
		if oldest.PreviewID == "" || item.ExpiresAt.Before(oldest.ExpiresAt) {
			oldest = item
		}
	}
	if len(s.pending) >= 64 {
		delete(s.pending, oldest.PreviewID)
	}
	s.pending[p.PreviewID] = p
}

func (s *previewStore) consume(id string) (Preview, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.pending[id]
	delete(s.pending, id)
	return p, ok && time.Now().Before(p.ExpiresAt)
}

type PreviewParams struct {
	Hosts []string `json:"hosts" doc:"Select one or more distinct hosts, @self or @all."`
	Tools []string `json:"tools,omitempty" doc:"Global mise selectors. Omit for all configured tools."`
}

func (f *manager) registerUpgrades(r *rpc.Registry) {
	rpc.Register(r, rpc.Spec{Name: "tools.preview", Summary: "Preview a one-time upgrade of selected global tools within each host's own requests.", LocalOnly: true, Capability: capability, Safety: rpc.ReadOnly,
		Notes:    []string{"Read-only. Confirm once on this coordinator with tools.confirm. Up to 64 pending previews are kept in memory for ten minutes."},
		Examples: []rpc.Example{{Title: "Preview two hosts", Params: PreviewParams{Hosts: []string{"mini", "ws1"}, Tools: []string{"node"}}}}}, f.preview)
	job.RegisterStart[Upgrade](r, rpc.Spec{Name: upgradeMethod, Summary: "Confirm one fleet tool upgrade and return the local coordinator job.", LocalOnly: true, Capability: capability, Safety: rpc.Mutating,
		Notes: []string{
			"Only preview-eligible targets can receive a guarded tools.update. All rechecks and sends share a 30-second dispatch window. Missed targets remain unsent or skipped. A lost reply can leave acceptance_unknown. No changes are queued for later.",
			"After an interruption, check job.wait or job.get on this coordinator. Use job.recover only after the coordinator job ends. Never infer acceptance from similar jobs.",
		},
		Examples: []rpc.Example{{Title: "Confirm a preview", Params: Confirm{Confirm: "preview_ABC"}, Result: job.ExampleStart(upgradeMethod)}}}, f.confirm)
	rpc.Register(r, rpc.Spec{Name: "job.recover", Summary: "Recheck confirmed target jobs by their saved identities without dispatching changes.", LocalOnly: true, Safety: rpc.ReadOnly,
		Notes:    []string{"Read-only view of a finished coordinator job. Does not overwrite the original record or retry unconfirmed changes. Missing target history leaves the outcome uncertain."},
		Examples: []rpc.Example{{Title: "Recheck known jobs", Params: Recover{JobID: "job_01J"}}}}, f.recover)
}

func (f *manager) preview(ctx context.Context, p PreviewParams) (Preview, error) {
	if p.Hosts == nil {
		return Preview{}, rpc.NewError(rpc.CodeBadRequest, "tools.preview requires hosts").WithField("hosts")
	}
	if err := (miseapi.Params{Tools: p.Tools}).Validate(); err != nil {
		return Preview{}, err
	}
	members, err := f.selectMembers(p.Hosts)
	if err != nil {
		return Preview{}, err
	}
	// A read need not declare a revision. The coordinator will make
	// guarded target calls using its own revision if later confirmed.
	ctx = rpc.WithClientRevision(ctx, []string{strconv.Itoa(rpc.APIRevision)})
	targets := make([]Target, len(members))
	pending := f.prepareReads(members, func(i int, entry ListEntry, gap string) {
		// Never persist transport diagnostics, even on skipped rows.
		entry.LastError = ""
		local := entry.Self && (slices.Contains(p.Hosts, Self) || p.Hosts[0] == All && entry.NodeID == "")
		targets[i] = Target{ListEntry: entry, local: local, Tools: []Tool{}, Reason: gap}
	})
	err = liveReads(ctx, len(pending), func(ctx context.Context, i int) {
		t := &targets[pending[i]]
		if _, gap := f.memberCaller(t.ListEntry); gap != "" {
			t.Reason = gap
			return
		}
		if gap := f.fresh(ctx, t.ListEntry, t.local); gap != "" {
			t.Reason = gap
			return
		}
		tools, c := f.tools(ctx, t.ListEntry, p.Tools)
		t.Tools = tools
		if c.State != "ok" {
			t.Reason = c.State
			return
		}
		if gap := f.canUpgrade(ctx, t.ListEntry); gap != "" {
			t.Reason = gap
			return
		}
		if !slices.ContainsFunc(tools, func(t Tool) bool { return t.Allowed != "" }) {
			t.Reason = "current"
			return
		}
		t.Eligible, t.Reason = true, ""
	})
	if err != nil {
		return Preview{}, err
	}
	preview := Preview{PreviewID: "preview_" + rand.Text(), ExpiresAt: time.Now().UTC().Add(10 * time.Minute), Targets: targets}
	f.previews.remember(preview)
	return preview, nil
}

// A clone may be outside the selection, asleep or unreachable. Never
// authorize a change or fetch a saved job by an ambiguous host ID.
func (f *manager) unique(m ListEntry) bool {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if !m.Self && f.self != nil && f.self.HostID == m.HostID {
		return false
	}
	for name, peer := range f.peers {
		if (m.Self || name != m.Host) && peer.snap.HostID == m.HostID {
			return false
		}
	}
	return true
}

func (f *manager) fresh(ctx context.Context, m ListEntry, local bool) string {
	if !f.unique(m) {
		return "ambiguous_identity"
	}
	if local {
		return ""
	}
	return f.binding(ctx, m)
}

func (f *manager) canUpgrade(ctx context.Context, m ListEntry) string {
	var doc rpc.MethodDoc
	c := f.read(ctx, m, "help.method", rpc.HelpMethodParams{Method: "tools.update"}, &doc)
	if c.State != "ok" {
		return c.State
	}
	if !doc.Available || doc.UnavailableReason != "" {
		return "upgrade_unavailable"
	}
	if doc.Name != "tools.update" || doc.Safety != rpc.Mutating || !slices.Contains(doc.Transports, "post") ||
		doc.Params == nil || doc.Params.AdditionalProperties != false || doc.Result == nil ||
		doc.Params.Properties["guard"] == nil || doc.Params.Properties["guard"].Type != "string" ||
		doc.Result.Properties["result"] == nil || doc.Result.Properties["result"].Type != "object" {
		return "incompatible_upgrade"
	}
	return ""
}

func (f *manager) confirm(_ context.Context, p Confirm) (job.Snapshot, error) {
	if err := p.Validate(); err != nil {
		return job.Snapshot{}, err
	}
	plan, ok := f.previews.consume(p.Confirm)
	if !ok {
		return job.Snapshot{}, rpc.NewError(rpc.CodeNotFound, "preview missing, expired or already confirmed. Check job.list on this coordinator before considering a new preview").WithField("preview_id")
	}
	u := Upgrade{PreviewID: plan.PreviewID, Targets: make([]Outcome, len(plan.Targets))}
	for i, t := range plan.Targets {
		state := "unsent"
		if !t.Eligible {
			state = "skipped"
			if t.Reason == "current" {
				state = "unchanged"
			}
		}
		u.Targets[i] = Outcome{Target: t, State: state}
	}
	return f.jobs.StartRecorded(upgradeMethod, u, func(ctx context.Context, o *job.Job) (any, error) {
		ctx = rpc.WithClientRevision(ctx, []string{strconv.Itoa(rpc.APIRevision)})
		return f.execute(ctx, o, u)
	})
}

// The caller serializes all checkpoint writes. If the write before a send
// fails, restore the unsent row before another worker can persist it.
// A later failed write must never erase evidence of an actual dispatch.
func (u Upgrade) checkpoint(o *job.Job, i int, t Outcome) error {
	previous := u.Targets[i]
	u.Targets[i] = t
	err := o.Checkpoint(u)
	if err != nil && previous.State == "unsent" && t.State == "acceptance_unknown" {
		u.Targets[i] = previous
	}
	return err
}

func (f *manager) execute(ctx context.Context, o *job.Job, u Upgrade) (any, error) {
	// Keep the dispatch window short. A slow host cannot defer changes to
	// others until after their eligibility has gone stale.
	dispatch, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var mu sync.Mutex
	save := func(i int, t Outcome) error {
		mu.Lock()
		defer mu.Unlock()
		return u.checkpoint(o, i, t)
	}
	initial := slices.Clone(u.Targets)
	err := fanout.Each(dispatch, 8, len(initial), func(ctx context.Context, i int) error {
		t := initial[i]
		if !t.Eligible {
			return nil
		}
		if err := f.dispatch(ctx, &t, func() error { return save(i, t) }); err != nil {
			t.State, t.Reason = "unsent", "history_unavailable"
			save(i, t)
			return err
		}
		return save(i, t)
	})
	cancel()
	// Read only jobs whose acceptance was positively identified.
	accepted := slices.Clone(u.Targets)
	wait, stop := context.WithTimeout(ctx, 15*time.Minute)
	defer stop()
	waitErr := fanout.Each(wait, 12, len(accepted), func(ctx context.Context, i int) error {
		t := accepted[i]
		if t.State != "accepted" {
			return nil
		}
		f.observe(ctx, &t, true)
		return save(i, t)
	})
	for i := range u.Targets {
		t := &u.Targets[i]
		switch t.State {
		case "unsent":
			if t.Reason == "" {
				t.Reason = "dispatch_interrupted"
			}
		case "accepted":
			t.State = "wait_interrupted"
			t.Reason = "wait_interrupted"
		}
	}
	state := u.State()
	if state == job.Unknown {
		return u, job.ErrUnverified
	}
	if err != nil {
		return u, err
	}
	if waitErr != nil {
		return u, waitErr
	}
	if state == job.Failed {
		return u, rpc.NewError(rpc.CodeUnavailable, "one or more fleet targets failed or were skipped. Check the target records")
	}
	return u, nil
}

func (f *manager) dispatch(ctx context.Context, t *Outcome, before func() error) error {
	skip := func(gap string) error { t.State, t.Reason = "skipped", gap; return nil }
	m := t.ListEntry
	if gap := f.fresh(ctx, m, t.local); gap != "" {
		return skip(gap)
	}
	if gap := f.canUpgrade(ctx, m); gap != "" {
		return skip(gap)
	}
	var names []string
	for _, v := range t.Tools {
		names = append(names, v.Name)
	}
	current, c := f.tools(ctx, m, names)
	if c.State != "ok" {
		return skip(c.State)
	}
	if !slices.Equal(current, t.Tools) {
		return skip("tools_changed")
	}
	if gap := f.fresh(ctx, m, t.local); gap != "" {
		return skip(gap)
	}
	call, gap := f.memberCaller(m)
	if gap != "" {
		return skip(gap)
	}
	var expected miseapi.Status
	for _, v := range current {
		expected.Tools = append(expected.Tools, v.Version)
		if v.Allowed != "" {
			expected.Outdated = append(expected.Outdated, miseapi.Tool{Name: v.Name, Latest: v.Allowed})
		}
	}
	params, _ := json.Marshal(miseapi.UpgradeParams{Params: miseapi.Params{Tools: names}, Guard: new(miseapi.Guard(m.HostID, m.InstanceID, expected))})
	// A crash from this durable boundary until a validated reply leaves
	// acceptance unknown. Never infer it from job.list or replay the POST.
	t.State = "acceptance_unknown"
	if err := before(); err != nil {
		return err
	}
	if ctx.Err() != nil {
		t.State, t.Reason = "unsent", "dispatch_interrupted"
		return nil
	}
	if _, gap := f.memberCaller(m); gap != "" {
		return skip(gap)
	}
	if !f.unique(m) {
		return skip("ambiguous_identity")
	}
	raw, err := call(ctx, "tools.update", params)
	if err != nil {
		t.Reason = string(rpc.AsError(err).Data.Code)
		var lost *client.LostReply
		if !errors.As(err, &lost) {
			t.State = "unsent"
		}
		return nil
	}
	if !job.ValidAcceptance(raw, "tools.update", m.HostID) {
		t.Reason = "invalid_reply"
		return nil
	}
	var accepted job.Snapshot
	json.Unmarshal(raw, &accepted)
	t.JobID, t.State = accepted.JobID, "accepted"
	return nil
}

// observe reads only the recorded job on the original identity. A new
// instance may answer after restart, but a replacement must never be asked.
func (f *manager) observe(ctx context.Context, t *Outcome, wait bool) {
	f.observeKind(ctx, t, wait, "tools.update")
}
func (f *manager) observeKind(ctx context.Context, t *Outcome, wait bool, kind string) {
	t.State, t.Reason = "wait_interrupted", "membership_changed"
	// A local job stays on this socket and host ID across tailnet renames.
	name := t.Host
	if t.Self {
		name = Self
	}
	current, ok := f.snapshot(name)
	if !ok {
		return
	}
	m := current.ListEntry
	if !m.Self && m.NodeID != t.NodeID || m.Self != t.Self || m.Endpoint != t.Endpoint || (m.HostID != "" && m.HostID != t.HostID) {
		return
	}
	// Before hydration, a missing host ID does not prove replacement.
	if _, gap := f.memberCaller(m); gap != "" {
		t.Reason = gap
		return
	}
	if gap := f.fresh(ctx, m, m.Self); gap != "" {
		t.Reason = gap
		return
	}
	var snap job.Snapshot
	var c Coverage
	if wait {
		// Leave room for identity checks and the reply even when this
		// worker starts late in the coordinator's shared wait window.
		deadline, _ := ctx.Deadline()
		remaining := time.Until(deadline) - 15*time.Second
		if remaining <= 0 {
			t.Reason = "timeout"
			return
		}
		var reply job.Waited
		c = f.read(ctx, m, "job.wait", job.WaitParams{JobID: t.JobID, Timeout: new(remaining.String())}, &reply)
		snap = reply.Snapshot
		if c.State == "ok" && reply.Done != snap.Done() {
			c.State = "invalid_reply"
		}
	} else {
		c = f.read(ctx, m, "job.get", job.GetParams{JobID: t.JobID}, &snap)
	}
	if c.State != "ok" {
		t.Reason = c.State
		return
	}
	if snap.JobID != t.JobID || snap.Kind != kind || snap.HostID != t.HostID || !slices.Contains(job.States, snap.State) {
		t.Reason = "invalid_reply"
		return
	}
	if snap.State == job.Running {
		t.Reason = "still_running"
		return
	}
	t.State, t.Reason = string(snap.State), ""
	if snap.Error != nil {
		t.Reason = string(snap.Error.Code)
	}
	if snap.Result == nil && snap.State != job.Succeeded {
		return
	}
	var r miseapi.Result
	if json.Unmarshal(snap.Result, &r) != nil || r.Upgraded == nil || r.Unchanged == nil || r.Unverified == nil || r.Outdated == nil && r.VerificationError == "" {
		t.State, t.Reason = "unknown", "invalid_result"
		return
	}
	safe := r.HistoryResult().(miseapi.Result)
	t.Result = &safe
	if snap.State == job.Succeeded && !verified(t.Tools, r) {
		t.State, t.Reason = "unknown", "inconsistent_readback"
	}
}

func verified(tools []Tool, r miseapi.Result) bool {
	if !r.Attempted || r.VerificationError != "" || len(r.Unverified) > 0 || r.Outdated == nil || len(*r.Outdated) > 0 {
		return false
	}
	pending := map[string]Tool{}
	for _, v := range tools {
		pending[v.Name] = v
	}
	for _, u := range r.Upgraded {
		v, ok := pending[u.Name]
		if !ok || v.Current != u.From || v.Allowed == "" || v.Allowed != u.To || v.Requested != u.RequestedBefore || v.Requested != u.RequestedAfter {
			return false
		}
		delete(pending, u.Name)
	}
	for _, u := range r.Unchanged {
		v, ok := pending[u.Name]
		if !ok || v.Version != u || v.Allowed != "" {
			return false
		}
		delete(pending, u.Name)
	}
	return len(pending) == 0
}

type Recover struct {
	JobID string `json:"job_id" doc:"Original tools.confirm job on this coordinator."`
}
type Recovery struct {
	JobID string `json:"job_id"`
	Upgrade
}

func (f *manager) recover(ctx context.Context, p Recover) (Recovery, error) {
	s, err := f.jobs.Get(p.JobID, false)
	if err != nil {
		return Recovery{}, err
	}
	if f.jobs.Private(s.Kind) {
		return Recovery{}, rpc.NewError(rpc.CodeBadRequest, "recovery requires a tools.confirm coordinator job").WithField("job_id")
	}
	if s.Kind != upgradeMethod && s.Kind != "fleet.tools.upgrade" {
		return Recovery{}, rpc.Errorf(rpc.CodeBadRequest, "job %s is %s. Recovery requires a tools.confirm coordinator job", s.JobID, s.Kind).WithField("job_id")
	}
	if !s.Done() {
		return Recovery{}, rpc.NewError(rpc.CodeBadRequest, "use job.wait until this coordinator's tools.confirm job ends")
	}
	var result Upgrade
	if json.Unmarshal(s.Result, &result) != nil || result.Targets == nil {
		return Recovery{}, rpc.NewError(rpc.CodeUnavailable, "no saved target records")
	}
	// Only modify the recovery view. Rows still queued at the deadline
	// need an explicit reason just like reads interrupted in flight.
	var pending []*Outcome
	for i := range result.Targets {
		t := &result.Targets[i]
		// A crash can leave the initial checkpoint in place before dispatch.
		if t.State == "unsent" && t.Eligible && t.Reason == "" {
			t.Reason = "dispatch_interrupted"
		}
		if t.JobID != "" && (t.State == "accepted" || t.State == "wait_interrupted" || t.State == "unknown" && t.Result == nil) {
			t.State, t.Reason = "wait_interrupted", "timeout"
			pending = append(pending, t)
		}
	}
	err = liveReads(ctx, len(pending), func(ctx context.Context, i int) {
		kind := "tools.update"
		if s.Kind == "fleet.tools.upgrade" {
			kind = "mise.upgrade"
		}
		f.observeKind(ctx, pending[i], false, kind)
	})
	return Recovery{JobID: p.JobID, Upgrade: result}, err
}
