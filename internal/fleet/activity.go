package fleet

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/jeremytondo/atelier/internal/fanout"
	"github.com/jeremytondo/atelier/internal/integrations/t3"
	"github.com/jeremytondo/atelier/internal/rexapi"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/t3api"
)

// Coverage is per source. An empty successful read is different from no read.
type Coverage struct {
	State string `json:"state" doc:"ok, truncated, a membership gap, or an RPC error code."`
}
type ActivityMember struct {
	ListEntry
	Rex Coverage `json:"rex"`
	T3  Coverage `json:"t3"`
}
type Work struct {
	Host     string `json:"host"`
	Source   string `json:"source"`
	State    string `json:"state"`
	Title    string `json:"title,omitempty"`
	Session  string `json:"session,omitempty"`
	Block    string `json:"block,omitempty"`
	ThreadID string `json:"thread_id,omitempty"`
	Link     string `json:"link,omitempty"`
}
type Activity struct {
	Hosts []ActivityMember `json:"hosts"`
	Work  []Work           `json:"work" doc:"Blocked and errored terminals and waiting threads first, then active work."`
}

// Resolve by the original member, never just by its display name.
func (f *manager) memberCaller(m ListEntry) (caller, string) {
	if m.Stale {
		return nil, "discovery_stale"
	}
	if m.Status != Online {
		return nil, string(m.Status)
	}
	if m.HostID == "" {
		return nil, "unknown_identity"
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	if m.Self && f.self != nil && f.self.HostID == m.HostID {
		return f.local.call, ""
	}
	if p := f.peers[m.Host]; !m.Self && p != nil && !p.snap.Stale && p.snap.Status == Online && p.snap.NodeID == m.NodeID && p.snap.HostID == m.HostID && p.snap.InstanceID == m.InstanceID && p.snap.Endpoint == m.Endpoint {
		return func(ctx context.Context, method string, raw json.RawMessage) (json.RawMessage, error) {
			return p.client.ForHost(m.HostID).Call(ctx, method, raw)
		}, ""
	}
	return nil, "membership_changed"
}

func (f *manager) read(ctx context.Context, m ListEntry, method string, params any, out any) Coverage {
	call, gap := f.memberCaller(m)
	if gap != "" {
		return Coverage{gap}
	}
	ctx = server.WithoutWS(ctx)
	st, err := callAs[server.Pong](ctx, call, "server.ping")
	if err != nil {
		return Coverage{string(rpc.AsError(err).Data.Code)}
	}
	if !st.Pong || (server.Status{APIRevision: st.APIRevision, APIMinRevision: st.APIMinRevision}).Compatibility() != "compatible" {
		return Coverage{"incompatible_revision"}
	}
	if st.HostID != m.HostID || st.InstanceID != m.InstanceID {
		return Coverage{"identity_changed"}
	}
	data, err := json.Marshal(params)
	if err != nil {
		return Coverage{"bad_request"}
	}
	raw, err := call(ctx, method, data)
	if err != nil {
		return Coverage{string(rpc.AsError(err).Data.Code)}
	}
	if !m.Self {
		// A successful HTTP reply may have followed a DNS reassignment.
		after, err := callAs[server.Pong](ctx, call, "server.ping")
		if err != nil {
			return Coverage{string(rpc.AsError(err).Data.Code)}
		}
		if !after.Pong || after.HostID != m.HostID || after.InstanceID != m.InstanceID {
			return Coverage{"identity_changed"}
		}
	}
	if _, gap = f.memberCaller(m); gap != "" {
		return Coverage{gap}
	}
	if json.Unmarshal(raw, out) != nil {
		return Coverage{"invalid_reply"}
	}
	return Coverage{"ok"}
}

// Record known gaps before the read budget starts. Only members that
// need a live read can time out while queued.
func (f *manager) prepareReads(members []Snapshot, initRow func(int, ListEntry, string)) []int {
	var pending []int
	for i, s := range members {
		_, gap := f.memberCaller(s.ListEntry)
		if gap == "" {
			pending = append(pending, i)
			gap = "timeout"
		}
		initRow(i, s.ListEntry, gap)
	}
	return pending
}

// Finish before the default CLI timeout, including when more hosts are
// selected than can run concurrently. Unstarted reads remain explicit gaps.
func liveReads(ctx context.Context, n int, read func(context.Context, int)) error {
	limited, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	fanout.Each(limited, 12, n, func(ctx context.Context, i int) error { read(ctx, i); return nil })
	return ctx.Err()
}

func (f *manager) activity(ctx context.Context, p StatusParams) (Activity, error) {
	if p.Hosts == nil {
		p.Hosts = []string{Self}
	}
	members, err := f.selectMembers(p.Hosts)
	if err != nil {
		return Activity{}, err
	}
	result := Activity{Hosts: make([]ActivityMember, len(members)), Work: []Work{}}

	pending := f.prepareReads(members, func(i int, entry ListEntry, gap string) {
		result.Hosts[i] = ActivityMember{ListEntry: entry, Rex: Coverage{gap}, T3: Coverage{gap}}
	})
	return collectActivity(ctx, result, pending, f.read)
}

// DirectActivity uses the same coverage, validation and priority as host.activity.
func DirectActivity(ctx context.Context, entry ListEntry, read func(context.Context, ListEntry, string, any, any) Coverage) (Activity, error) {
	result := Activity{Hosts: []ActivityMember{{ListEntry: entry, Rex: Coverage{"timeout"}, T3: Coverage{"timeout"}}}, Work: []Work{}}
	return collectActivity(ctx, result, []int{0}, read)
}

func collectActivity(ctx context.Context, result Activity, pending []int, read func(context.Context, ListEntry, string, any, any) Coverage) (Activity, error) {
	work := make([][]Work, len(pending)*2)
	err := liveReads(ctx, 2*len(pending), func(ctx context.Context, i int) {
		m := &result.Hosts[pending[i/2]]
		if i%2 == 0 {
			var sessions rexapi.Sessions
			m.Rex = read(ctx, m.ListEntry, "rex.sessions", struct{}{}, &sessions)
			if m.Rex.State != "ok" {
				return
			}
			if sessions.Sessions == nil {
				m.Rex.State = "invalid_reply"
				return
			}
			for _, session := range sessions.Sessions {
				for _, window := range session.Windows {
					for _, b := range window.Blocks {
						a := b.Agent
						if a == nil || (a.State != "blocked" && a.State != "error" && a.State != "working") {
							continue
						}
						if session.ID == "" || b.ID == "" {
							m.Rex.State = "truncated"
							continue
						}
						work[i] = append(work[i], Work{Host: m.Host, Source: "rex", State: a.State, Title: cmp.Or(a.Title, b.Title, b.Label), Session: session.ID, Block: b.ID})
					}
				}
			}
			return
		}
		var threads t3api.Threads
		m.T3 = read(ctx, m.ListEntry, "t3.threads", t3api.ThreadsParams{ActiveOnly: true, Limit: new(500)}, &threads)
		if m.T3.State != "ok" {
			return
		}
		if threads.Threads == nil {
			m.T3.State = "invalid_reply"
			return
		}
		if threads.Truncated || threads.Total > len(threads.Threads) {
			m.T3.State = "truncated"
		}
		for _, t := range threads.Threads {
			if t.ID == "" {
				m.T3.State = "truncated"
				continue
			}
			if !slices.Contains(t3.ActiveStatuses, t.Status) {
				continue
			}
			work[i] = append(work[i], Work{Host: m.Host, Source: "t3", State: t.Status, Title: t.Title, ThreadID: t.ID, Link: t.Link})
		}
	})
	priority := func(w Work) int {
		switch w.State {
		case "blocked", "error", "waiting":
			return 0
		}
		return 1
	}
	for _, items := range work {
		result.Work = append(result.Work, items...)
	}
	slices.SortStableFunc(result.Work, func(a, b Work) int { return priority(a) - priority(b) })
	return result, err
}
