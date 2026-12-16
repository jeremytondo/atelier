package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jeremytondo/atelier/internal/fleet"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/macapp"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/serviceapi"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
)

func serveUpdate(t *testing.T, ts *testserver.Server, install serviceapi.UpdateResult) *atomic.Int32 {
	t.Helper()
	calls := new(atomic.Int32)
	job.RegisterStart[serviceapi.UpdateResult](ts.Registry(), rpc.Spec{Name: serviceapi.UpdateMethod, Safety: rpc.Mutating, Summary: "Update Atelier."},
		func(_ context.Context, p serviceapi.UpdateParams) (job.Snapshot, error) {
			if p.HostID != ts.HostID() {
				t.Errorf("wrong update target %+v", p)
			}
			calls.Add(1)
			return ts.Jobs().Start(serviceapi.UpdateMethod, func(context.Context, *job.Job) (any, error) { return install, nil })
		})
	return calls
}

var sameCore = serviceapi.UpdateResult{Previous: "v0.4.0", Installed: "0.4.0", Running: "v0.4.0"}

func TestUpdatePreflightAndReconnect(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, tc := range []string{"lost start", "lost wait", "no wait", "invalid", "old server"} {
		t.Run(tc, func(t *testing.T) {
			ts := testserver.Start(t)
			called := new(atomic.Int32)
			if tc != "old server" {
				called = serveUpdate(t, ts, sameCore)
			}
			var waits atomic.Int32
			proxy := recoveryProxy(t, ts, func(w http.ResponseWriter, r *http.Request, m string, next http.Handler) {
				if m == serviceapi.UpdateMethod && tc == "lost start" {
					next.ServeHTTP(httptest.NewRecorder(), r)
					panic(http.ErrAbortHandler)
				}
				if m == "job.wait" && waits.Add(1) == 1 && tc == "lost wait" {
					panic(http.ErrAbortHandler)
				}
				next.ServeHTTP(w, r)
			})
			args := []string{"--endpoint", proxy.host, "update", "--json"}
			if tc == "no wait" {
				args = append(args, "--no-wait")
			}
			if tc == "invalid" {
				args = append(args, "host_id=other")
			}
			out, stderr, code := cli(t, "", args...)
			ok := false
			switch tc {
			case "lost start":
				ok = code != 0 && called.Load() == 1 && strings.Contains(stderr, "acceptance unknown")
			case "lost wait":
				ok = code == 0 && called.Load() == 1 && waits.Load() == 2 && strings.Contains(out, "unchanged")
			case "no wait":
				ok = code == 0 && called.Load() == 1 && waits.Load() == 0 && strings.Contains(out, `"state":"running"`)
			case "invalid":
				ok = code == 2 && called.Load() == 0
			case "old server":
				ok = code == 4 && strings.Contains(stderr, "initial local upgrade")
			}
			if !ok {
				t.Fatalf("calls %d waits %d exit %d %s %s", called.Load(), waits.Load(), code, out, stderr)
			}
		})
	}
}

func TestUpdateMacActivation(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	before := macapp.Build{Version: "0.3.1", Build: "360", Core: "v0.4.0"}
	after := before
	after.Build = "361"
	for _, tc := range []string{"activated", "stalled", "closed", "stale server"} {
		t.Run(tc, func(t *testing.T) {
			ts := tailnetServer(t, 1, "me@example.com")
			next := after
			if tc == "stale server" {
				next.Core = "v0.5.0"
			}
			install := serviceapi.UpdateResult{Previous: before.Core, Running: before.Core, Installed: next.Core, PreviousApp: &before, App: &next}
			calls := serveUpdate(t, ts, install)
			rpc.Register(ts.Registry(), rpc.Spec{Name: "host.mac_version", Safety: rpc.ReadOnly, Summary: "Read app builds."}, func(context.Context, struct{}) (macapp.Versions, error) {
				v := macapp.Versions{State: "running", Installed: &next, Running: &next}
				switch tc {
				case "stalled":
					v.Running = &before
					v.Update = "stalled"
				case "closed":
					v.State = "not_running"
					v.Running = nil
				case "stale server":
					v.Update = "stalled"
				}
				return v, nil
			})
			out, stderr, code := cli(t, "", "--endpoint", "http://"+ts.Tailnet, "update", "--json")
			var got updateRow
			if json.Unmarshal([]byte(out), &got) != nil || got.HostID != ts.HostID() || calls.Load() != 1 || tc == "activated" && (got.Status != "updated" || got.RunningApp == nil || *got.RunningApp != next || got.RunningCore != next.Core || code != 0) || tc != "activated" && (got.Status != "pending" || code == 0) {
				t.Fatalf("exit %d %s %s", code, out, stderr)
			}
		})
	}
}

func TestFleetUpdate(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	peer := tailnetServer(t, 1, "me@example.com")
	old := tailnetServer(t, 1, "me@example.com")
	remoteCalls := serveUpdate(t, peer, sameCore)
	local := fleetCoordinator(t, "", func(context.Context) ([]fleet.Peer, error) {
		return []fleet.Peer{
			{Host: "dev", NodeID: "nWS1", Target: "http://" + peer.Tailnet},
			{Host: "old", Target: "http://" + old.Tailnet},
			{Host: "sleep", NodeID: "three", Offline: true, Target: "http://" + peer.Tailnet},
		}, nil
	})
	localCalls := serveUpdate(t, local, sameCore)
	host := "unix://" + local.Socket
	out, stderr, code := cli(t, "", "--endpoint", host, "fleet", "update", "--json")
	var result struct{ Peers []updateRow }
	if json.Unmarshal([]byte(out), &result) != nil || code == 0 || remoteCalls.Load() != 1 || localCalls.Load() != 1 || len(result.Peers) != 4 {
		t.Fatalf("local %d remote %d exit %d %s %s", localCalls.Load(), remoteCalls.Load(), code, out, stderr)
	}
	for _, r := range result.Peers {
		if r.Status != map[string]string{"mini": "unchanged", "dev": "unchanged", "sleep": "offline", "old": "unsupported"}[r.Host] {
			t.Fatalf("row %+v", r)
		}
	}
	out, stderr, code = cli(t, "", "--endpoint", host, "fleet", "update", "hosts=dev")
	if code != 0 || !strings.Contains(out, "unchanged") || remoteCalls.Load() != 2 || localCalls.Load() != 1 {
		t.Fatalf("selection exit %d %s %s", code, out, stderr)
	}
	_, _, code = cli(t, "", "--endpoint", "http://"+peer.Tailnet, "fleet", "update")
	if code == 0 || remoteCalls.Load() != 2 {
		t.Fatal("allowed a remote coordinator")
	}
}

func TestFleetUpdateRefusesExpandedSelection(t *testing.T) {
	cmd := newRootCmd(nil)
	err := new(globalFlags).updateFleet(cmd, map[string]any{"hosts": []any{"mini"}}, json.RawMessage(`{"peers":[{"host":"mini"},{"host":"other"}]}`))
	if err == nil || rpc.AsError(err).Data.Code != rpc.CodeRefused {
		t.Fatalf("unexpected dispatch: %v", err)
	}
}
