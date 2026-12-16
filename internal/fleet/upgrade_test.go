package fleet

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
)

func TestRecoverTimedOutQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newManager(func(ctx context.Context) ([]Peer, error) { <-ctx.Done(); return nil, ctx.Err() }, (&recorder{}).publish, discard)
		f.jobs = job.NewEngine(t.Context(), nil)
		reg := rpc.NewWithConnection(nil, func(context.Context) rpc.Connection { return rpc.Connection{Local: true} })
		f.register(reg)
		u := Upgrade{PreviewID: "preview_fixture"}
		for i := range 15 {
			host := fmt.Sprintf("peer%d", i)
			entry := ListEntry{Host: host, HostID: "h" + host, Status: Online, NodeID: "n" + host}
			f.peers[host] = &peer{snap: Snapshot{ListEntry: entry}}
			u.Targets = append(u.Targets, Outcome{Target: Target{ListEntry: entry}, JobID: "job_" + host, State: "accepted"})
		}
		for _, state := range []string{"unsent", "succeeded", "acceptance_unknown"} {
			u.Targets = append(u.Targets, Outcome{Target: Target{Eligible: true}, State: state})
		}
		start, err := f.jobs.Start(upgradeMethod, func(context.Context, *job.Job) (any, error) { return u, nil })
		if err != nil {
			t.Fatal(err)
		}
		saved, err := f.jobs.Await(t.Context(), start.JobID, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		params, _ := json.Marshal(Recover{JobID: start.JobID})
		raw, err := reg.Call(t.Context(), "job.recover", params)
		var result Recovery
		if err != nil || json.Unmarshal(raw, &result) != nil || len(result.Targets) != len(u.Targets) {
			t.Fatal(err, string(raw))
		}
		for i, got := range result.Targets {
			want := u.Targets[i]
			if want.State == "unsent" {
				want.Reason = "dispatch_interrupted"
			}
			if want.State == "accepted" {
				want.State, want.Reason = "wait_interrupted", "timeout"
			}
			if got.State != want.State || got.Reason != want.Reason || got.JobID != want.JobID {
				t.Errorf("target %d: %s %s", i, got.State, got.Reason)
			}
		}
		if after, err := f.jobs.Get(start.JobID, false); err != nil || string(after.Result) != string(saved.Result) {
			t.Fatal("history mutated", err)
		}
	})
}

func TestPreviewExpiryAndEviction(t *testing.T) {
	var store previewStore
	expiry := time.Now().Add(10 * time.Minute)
	for i := range 65 {
		store.remember(Preview{PreviewID: fmt.Sprint(i), ExpiresAt: expiry.Add(time.Duration(i) * time.Second)})
	}
	if _, ok := store.consume("0"); ok {
		t.Fatal("oldest preview was retained")
	}
	if _, ok := store.consume("1"); !ok {
		t.Fatal("newer preview lost")
	}
	if _, ok := store.consume("1"); ok {
		t.Fatal("preview reused")
	}
	store.remember(Preview{PreviewID: "expired", ExpiresAt: time.Now().Add(-time.Minute)})
	if _, ok := store.consume("expired"); ok {
		t.Fatal("preview did not expire")
	}
}

func TestUpgradeState(t *testing.T) {
	u := Upgrade{Targets: []Outcome{{State: "unchanged"}, {State: "succeeded"}}}
	if got := u.State(); got != job.Succeeded {
		t.Fatal(got)
	}
	for _, state := range []string{"failed", "canceled", "unsent", "skipped"} {
		u.Targets[0].State = state
		if got := u.State(); got != job.Failed {
			t.Fatal(state, got)
		}
	}
	for _, state := range []string{"accepted", "acceptance_unknown", "wait_interrupted", "unknown"} {
		u.Targets[1].State = state
		if got := u.State(); got != job.Unknown {
			t.Fatal(state, got)
		}
	}
}

func TestRecoverWithoutFreshHostID(t *testing.T) {
	f := newManager(func(context.Context) ([]Peer, error) {
		t.Fatal("unexpected discovery for an unavailable target")
		return nil, nil
	}, (&recorder{}).publish, discard)
	saved := ListEntry{Host: "dev", HostID: "original", NodeID: "vm", Endpoint: "http://dev", Status: Online}
	for _, tc := range []struct {
		status       State
		stale        bool
		hostID, want string
	}{
		{Offline, false, "", "offline"},
		{Unreachable, false, "", "unreachable"},
		{Connecting, false, "", "connecting"},
		{Offline, true, "", "discovery_stale"},
		{Offline, false, "other", "membership_changed"},
		{Online, false, "", "unknown_identity"},
	} {
		now := saved
		now.Status, now.Stale, now.HostID = tc.status, tc.stale, tc.hostID
		f.peers["dev"] = &peer{snap: Snapshot{ListEntry: now}}
		out := Outcome{Target: Target{ListEntry: saved}, State: "accepted", JobID: "job_original"}
		f.observe(t.Context(), &out, false)
		if out.State != "wait_interrupted" || out.Reason != tc.want || out.JobID != "job_original" {
			t.Errorf("want %s, got %+v", tc.want, out)
		}
	}
}

func TestPreviewKeepsKnownGapsWhenQueueTimesOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newManager(func(ctx context.Context) ([]Peer, error) { <-ctx.Done(); return nil, ctx.Err() }, (&recorder{}).publish, discard)
		for i := range 12 {
			host := fmt.Sprintf("busy%d", i)
			f.peers[host] = &peer{snap: Snapshot{ListEntry: ListEntry{Host: host, HostID: host, Status: Online}}}
		}
		f.peers["sleep"] = &peer{snap: Snapshot{ListEntry: ListEntry{Host: "sleep", Status: Offline}}}
		p, err := f.preview(t.Context(), ToolsParams{StatusParams: StatusParams{Hosts: []string{All}}})
		if err != nil || len(p.Targets) != 13 || p.Targets[12].Reason != "offline" || p.Targets[0].Reason != "timeout" {
			t.Fatal(err, p.Targets)
		}
	})
}

func TestFailedDispatchCheckpoint(t *testing.T) {
	// An engine without private history rejects every checkpoint.
	e := job.NewEngine(t.Context(), nil)
	start, err := e.Start(upgradeMethod, func(_ context.Context, o *job.Job) (any, error) {
		u := Upgrade{Targets: []Outcome{{State: "unsent"}}}
		attempt := Outcome{State: "acceptance_unknown"}
		if u.checkpoint(o, 0, attempt) == nil || u.Targets[0].State != "unsent" {
			t.Error("failed pre-dispatch write leaked an unknown acceptance")
		}
		u.Targets[0] = attempt
		if u.checkpoint(o, 0, Outcome{State: "accepted", JobID: "job_1"}) == nil || u.Targets[0].JobID != "job_1" {
			t.Error("failed post-dispatch write lost accepted job")
		}
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Await(t.Context(), start.JobID, time.Second); err != nil {
		t.Fatal(err)
	}
}
