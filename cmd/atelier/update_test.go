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
			rpc.Register(ts.Registry(), rpc.Spec{Name: "atelier.version", Safety: rpc.ReadOnly, Summary: "Read app builds."}, func(context.Context, struct{}) (serviceapi.AtelierVersion, error) {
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
				return serviceapi.AtelierVersion{Mac: &v}, nil
			})
			out, stderr, code := cli(t, "", "--endpoint", "http://"+ts.Tailnet, "update", "--json")
			var got updateRow
			oneHost(t, out, &got)
			if got.HostID != ts.HostID() || calls.Load() != 1 || tc == "activated" && (got.Status != "updated" || got.RunningApp == nil || *got.RunningApp != next || got.RunningCore != next.Core || code != 0) || tc != "activated" && (got.Status != "pending" || code == 0) {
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
	t.Setenv("ATELIER_SOCKET", local.Socket)
	out, stderr, code := cli(t, "", "update", "--host", "@all", "--json")
	var result struct {
		Peers []updateRow `json:"hosts"`
	}
	if json.Unmarshal([]byte(out), &result) != nil || code == 0 || remoteCalls.Load() != 1 || localCalls.Load() != 1 || len(result.Peers) != 4 {
		t.Fatalf("local %d remote %d exit %d %s %s", localCalls.Load(), remoteCalls.Load(), code, out, stderr)
	}
	for _, r := range result.Peers {
		if r.Status != map[string]string{"mini": "unchanged", "dev": "unchanged", "sleep": "offline", "old": "unsupported"}[r.Host] {
			t.Fatalf("row %+v", r)
		}
	}
	out, stderr, code = cli(t, "", "update", "--endpoint", "http://"+peer.Tailnet)
	if code != 0 || !strings.Contains(out, "unchanged") || remoteCalls.Load() != 2 || localCalls.Load() != 1 {
		t.Fatalf("selection exit %d %s %s", code, out, stderr)
	}
	_, _, code = cli(t, "", "--endpoint", "http://"+peer.Tailnet, "update", "--host", "@all")
	if code == 0 || remoteCalls.Load() != 2 {
		t.Fatal("allowed a remote coordinator")
	}
}

func TestFleetUpdateRefusesExpandedSelection(t *testing.T) {
	ts := testserver.Start(t)
	t.Setenv("ATELIER_SOCKET", ts.Socket)
	rpc.Register(ts.Registry(), rpc.Spec{Name: "host.list", Summary: "Wrong selection", Safety: rpc.ReadOnly}, func(context.Context, fleet.ListParams) (fleet.Inventory, error) {
		return fleet.Inventory{Hosts: []fleet.Snapshot{{ListEntry: fleet.ListEntry{Host: "mini"}}, {ListEntry: fleet.ListEntry{Host: "other"}}}}, nil
	})
	if _, detail, code := cli(t, "", "update", "--host", "mini", "--host", "dev"); code != exitCode(rpc.CodeRefused) || !strings.Contains(detail, "different selection") {
		t.Fatal(code, detail)
	}
}

func TestPendingPeerKeepsCoordinatorRunning(t *testing.T) {
	peer := testserver.Start(t)
	changed := sameCore
	changed.Running, changed.Installed = "v0.5.0", "0.5.0"
	calls := serveUpdate(t, peer, changed)
	local := fleetCoordinator(t, "", func(context.Context) ([]fleet.Peer, error) {
		return []fleet.Peer{{Host: "dev", Target: "unix://" + peer.Socket}}, nil
	})
	here := serveUpdate(t, local, sameCore)
	t.Setenv("ATELIER_SOCKET", local.Socket)
	if _, _, code := cli(t, "", "update", "--host", "@all", "--no-wait"); code != 2 || here.Load() != 0 || calls.Load() != 0 {
		t.Fatal("unverified dispatch", code)
	}
	out, detail, code := cli(t, "", "update", "--host", "@all", "--json")
	if code == 0 || calls.Load() != 1 || here.Load() != 0 || !strings.Contains(out, `"status":"pending"`) || !strings.Contains(out, `"status":"skipped"`) {
		t.Fatal(code, out, detail)
	}
}

func TestNamedCoordinatorRechecksDiscovery(t *testing.T) {
	local := fleetCoordinator(t, "", func(context.Context) ([]fleet.Peer, error) {
		return []fleet.Peer{{Host: "mini", Self: true, DNSName: "mini.example", NodeID: "nMini"}, {Host: "sleep", Offline: true}}, nil
	})
	t.Setenv("ATELIER_SOCKET", local.Socket)
	calls := serveUpdate(t, local, sameCore)
	old := directHost
	defer func() { directHost = old }()
	directHost = func(context.Context, string) (fleet.ListEntry, error) {
		return fleet.ListEntry{Host: "mini", Self: true, DNSName: "mini.example", NodeID: "replacement"}, nil
	}
	out, detail, code := cli(t, "", "update", "--host", "mini", "--host", "sleep", "--json")
	if code == 0 || !strings.Contains(out, "membership changed") || calls.Load() != 0 {
		t.Fatal(code, out, detail, calls.Load())
	}
	out, detail, code = cli(t, "", "update", "--host", "@self", "--host", "sleep", "--json")
	if calls.Load() != 1 {
		t.Fatal(code, out, detail, calls.Load())
	}
	out, _, _ = cli(t, "", "activity", "--host", "mini", "--json")
	if string(hostRow(t, out)["self"]) != "true" {
		t.Fatal(out)
	}
}
