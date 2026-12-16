package main

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/fleet"
	"github.com/jeremytondo/atelier/internal/rexapi"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/t3api"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
)

func TestFleetActivityHandoff(t *testing.T) {
	local := testserver.StartWith(t, testserver.Options{Hostname: "mini"})
	peer := testserver.StartWith(t, testserver.Options{Hostname: "dev"})
	var focused atomic.Int32
	rpc.Register(peer.Registry(), rpc.Spec{Name: "rex.sessions", Safety: rpc.ReadOnly, Summary: "fixture"}, func(context.Context, struct{}) (rexapi.Sessions, error) {
		b := rexapi.Block{ID: "block:2", Agent: &rexapi.Agent{Record: rexapi.Record{State: "blocked", Title: "Build", Message: "private"}}}
		return rexapi.Sessions{Sessions: []rexapi.Session{{ID: "session:1", Windows: []rexapi.Window{{Blocks: []rexapi.Block{b}}}}}}, nil
	})
	rpc.Register(peer.Registry(), rpc.Spec{Name: "rex.focus", Safety: rpc.Mutating, Summary: "fixture"}, func(_ context.Context, p rexapi.FocusParams) (struct{}, error) {
		if p.Session == "session:1" && p.Block == "block:2" {
			focused.Add(1)
		}
		return struct{}{}, nil
	})
	rpc.Register(local.Registry(), rpc.Spec{Name: "t3.threads", Safety: rpc.ReadOnly, Summary: "fixture"}, func(_ context.Context, p t3api.ThreadsParams) (t3api.Threads, error) {
		if !p.ActiveOnly || p.Limit == nil || *p.Limit != 500 {
			return t3api.Threads{}, rpc.NewError(rpc.CodeBadRequest, "missing filter")
		}
		return t3api.Threads{Threads: []t3api.Thread{{ID: "busy", Status: "running"}, {ID: "waiting-id", Status: "waiting", Title: "Build", Link: "t3-thread://fixture/waiting-id"}}, Total: 3, Truncated: true}, nil
	})
	rpc.Register(peer.Registry(), rpc.Spec{Name: "t3.threads", Safety: rpc.ReadOnly, Summary: "fixture"}, func(context.Context, t3api.ThreadsParams) (t3api.Threads, error) {
		return t3api.Threads{}, rpc.NewError(rpc.CodeRefused, "private")
	})
	fleet.Register(local.Server, fleet.Config{Source: func(context.Context) ([]fleet.Peer, error) {
		return []fleet.Peer{{Host: "dev", Target: "unix://" + peer.Socket}, {Host: "sleep", Offline: true}}, nil
	}})
	dst := "unix://" + local.Socket
	t.Setenv("ATELIER_SOCKET", local.Socket)
	var report fleet.Activity
	testutil.WaitFor(t, 5*time.Second, func() bool {
		raw := peerPOST(t, dst, "host.activity", `{"hosts":["@all"]}`).Result
		return json.Unmarshal(raw, &report) == nil && len(report.Work) == 3
	})
	if report.Work[0].Block != "block:2" || report.Work[1].ThreadID != "waiting-id" || report.Work[2].ThreadID != "busy" || report.Hosts[0].T3.State != "refused" || report.Hosts[1].T3.State != "truncated" || report.Hosts[1].Rex.State != "not_found" || report.Hosts[2].Rex.State != "offline" {
		t.Fatal(report)
	}
	for _, opt := range [][]string{nil, {"--json"}} {
		out, err, code := cli(t, "", append([]string{"activity", "--host", "mini", "--host", "dev"}, opt...)...)
		if code == 0 || strings.Contains(out, "private") || strings.Contains(out, "sleep") || !strings.Contains(out, "session:1") || !strings.Contains(out, "t3-thread://fixture/waiting-id") || !strings.Contains(out, "truncated") {
			t.Fatalf("%d %s %s", code, out, err)
		}
	}
	if focused.Load() != 0 {
		t.Fatal("activity moved focus")
	}
	if r := peerPOST(t, dst, "host.call", `{"hosts":["dev"],"method":"rex.focus","params":{"session":"session:1","block":"block:2"}}`); r.Error != nil || focused.Load() != 1 {
		t.Fatal(r)
	}
}

func TestFleetActivityEmptyCoverage(t *testing.T) {
	local, peer := fleetServer(t)
	rpc.Register(local.Registry(), rpc.Spec{Name: "rex.sessions", Safety: rpc.ReadOnly, Summary: "fixture"}, func(context.Context, struct{}) (rexapi.Sessions, error) {
		return rexapi.Sessions{Sessions: []rexapi.Session{}}, nil
	})
	rpc.Register(local.Registry(), rpc.Spec{Name: "t3.threads", Safety: rpc.ReadOnly, Summary: "fixture"}, func(context.Context, t3api.ThreadsParams) (t3api.Threads, error) {
		return t3api.Threads{Threads: []t3api.Thread{}}, nil
	})
	rpc.Register(peer.Registry(), rpc.Spec{Name: "t3.threads", Safety: rpc.ReadOnly, Summary: "fixture"}, func(context.Context, t3api.ThreadsParams) (t3api.Threads, error) {
		return t3api.Threads{Threads: []t3api.Thread{}, Truncated: true}, nil
	})
	for _, tc := range []struct{ host, want string }{{"mini", "No active work."}, {"ws1", "Coverage is incomplete"}, {"air", "No activity sources answered"}} {
		target := map[string]string{"mini": local.Socket, "ws1": peer.Socket, "air": t.TempDir() + "/gone.sock"}[tc.host]
		out, err, code := cli(t, "", "--endpoint", "unix://"+target, "activity")
		if (code == 0) != (tc.host == "mini") || !strings.Contains(out, tc.want) {
			t.Errorf("%s: %d %s %s", tc.host, code, out, err)
		}
	}
}

func TestFleetActivityEscapesHandoff(t *testing.T) {
	_, peer := fleetServer(t)
	rpc.Register(peer.Registry(), rpc.Spec{Name: "t3.threads", Safety: rpc.ReadOnly, Summary: "fixture"}, func(context.Context, t3api.ThreadsParams) (t3api.Threads, error) {
		return t3api.Threads{Threads: []t3api.Thread{{ID: "waiting\trow", Link: "link\x1b[2J\n", Status: "waiting"}}}, nil
	})
	args := []string{"--endpoint", "unix://" + peer.Socket, "activity"}
	out, stderr, code := cli(t, "", args...)
	if code == 0 || strings.ContainsRune(out, '\x1b') || !strings.Contains(out, `waiting\x09row link\x1b[2J\x0a`) {
		t.Fatalf("%d %q %s", code, out, stderr)
	}
	raw, _, code := cli(t, "", append(args, "--json")...)
	var a fleet.Activity
	if code == 0 || json.Unmarshal([]byte(raw), &a) != nil || len(a.Work) != 1 || a.Work[0].Link != "link\x1b[2J\n" {
		t.Fatalf("structured handoff changed: %q", raw)
	}
}
