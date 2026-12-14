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
		raw, err := reg.Call(t.Context(), "fleet.tools.recover", params)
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
