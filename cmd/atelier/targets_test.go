package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/fleet"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/testutil"
)

func TestRejectSelectionsBeforeDispatch(t *testing.T) {
	for _, args := range []string{
		"server restart --host mini", "os update --host @all", "api call server.status --host @self --host mini",
		"service restart atelier --host mini --host mini", "job list --host @all", "status --host mini --endpoint /tmp/test",
		"status --host @self --host @all", "status --host mini --host mini", "status --host=",
		"status --endpoint= --json", "status --endpoint /tmp/a --endpoint /tmp/b",
		"whoami --server local", "whoami -S local", "server run --serve-socket /tmp/unused.sock",
	} {
		ran, _, stderr, code := runStubbed(t, strings.Fields(args))
		if ran || code != 2 {
			t.Errorf("%s ran=%v code=%d %s", args, ran, code, stderr)
		}
	}
}

func hostRow(t *testing.T, data string) map[string]json.RawMessage {
	t.Helper()
	var r struct {
		Hosts []map[string]json.RawMessage `json:"hosts"`
	}
	if json.Unmarshal([]byte(data), &r) != nil || len(r.Hosts) != 1 {
		t.Fatalf("want one host: %s", data)
	}
	return r.Hosts[0]
}

func TestDirectAndMixedLiveChecks(t *testing.T) {
	peer := startServer(t)
	t.Setenv("ATELIER_SOCKET", filepath.Join(t.TempDir(), "stopped.sock"))
	old := directHost
	defer func() { directHost = old }()
	directHost = func(ctx context.Context, name string) (fleet.ListEntry, error) {
		if name != "mini" {
			t.Errorf("unexpected name %s", name)
		}
		return fleet.ListEntry{Host: "mini", Status: fleet.Online, Endpoint: "unix://" + peer.Socket}, nil
	}
	out, detail, code := cli(t, "", "status", "--host", "mini", "--json")
	if code != 0 || hostRow(t, out)["host_status"] == nil {
		t.Fatal(code, out, detail)
	}
	local := startServer(t)
	fleet.Register(local.Server, fleet.Config{Source: func(context.Context) ([]fleet.Peer, error) {
		return []fleet.Peer{{Host: "mini", Target: "unix://" + peer.Socket}, {Host: "asleep", Offline: true}}, nil
	}})
	t.Setenv("ATELIER_SOCKET", local.Socket)
	testutil.WaitFor(t, 5*time.Second, func() bool {
		raw, _ := local.Registry().Call(t.Context(), "host.list", nil)
		return strings.Contains(string(raw), peer.HostID())
	})
	for _, format := range [][]string{nil, {"--json"}} {
		args := append([]string{"status", "--host", "mini", "--host", "asleep"}, format...)
		out, detail, code := cli(t, "", args...)
		if code != 7 || !strings.Contains(out, "offline") || !strings.Contains(out, "mini") || !strings.Contains(out, "ws1") {
			t.Fatal(code, out, detail)
		}
	}
	out, detail, code = cli(t, "", "hosts", "--host", "@all", "--json")
	if code != 0 || !strings.Contains(out, "offline") || strings.Contains(out, "host_status") {
		t.Fatal(code, out, detail)
	}
	if _, _, code := cli(t, "", "hosts", "--host", "@self", "--host", "ws1"); code != 2 {
		t.Fatalf("alias accepted: %d", code)
	}
}

func TestDestinationBinding(t *testing.T) {
	ts := tailnetServer(t, 1, "me@example.com")
	target, err := client.Resolve(t.Context(), "http://"+ts.Tailnet)
	if err != nil {
		t.Fatal(err)
	}
	for _, constraint := range []string{"host", "node"} {
		bad := target
		if constraint == "host" {
			bad.HostID = "replaced"
		} else {
			bad.NodeID = "different"
		}
		c := client.New(bad)
		_, err = c.Call(t.Context(), "server.status", nil)
		c.Close()
		if err == nil || rpc.AsError(err).Data.Code != rpc.CodeRefused {
			t.Fatal(constraint, err)
		}
	}
}

func oneHost(t *testing.T, out string, v any) {
	t.Helper()
	raw, err := json.Marshal(hostRow(t, out))
	if err != nil {
		t.Fatal(err)
	}
	oneLine(t, string(raw)+"\n", v)
}

func TestNodeReassignedBeforeDirectChange(t *testing.T) {
	peer := startServer(t)
	calls := serveUpdate(t, peer, sameCore)
	old := directHost
	defer func() { directHost = old }()
	lookups := 0
	directHost = func(context.Context, string) (fleet.ListEntry, error) {
		lookups++
		node := "original"
		if lookups > 1 {
			node = "replacement"
		}
		return fleet.ListEntry{Host: "mini", NodeID: node, Endpoint: "unix://" + peer.Socket, Status: fleet.Online}, nil
	}
	_, detail, code := cli(t, "", "update", "--host", "mini")
	if code != exitCode(rpc.CodeRefused) || !strings.Contains(detail, "membership changed") || calls.Load() != 0 {
		t.Fatal(code, detail, calls.Load())
	}
}

func TestRevisionNineCoordinatorReportsOnlyKnownIdentity(t *testing.T) {
	local := startServer(t)
	t.Setenv("ATELIER_SOCKET", local.Socket)
	local.Registry().Remove("server.ping")
	rpc.Register(local.Registry(), rpc.Spec{Name: "server.ping", Summary: "Revision nine ping", Safety: rpc.ReadOnly}, func(context.Context, struct{}) (server.Pong, error) {
		return server.Pong{Pong: true, APIRevision: 9, APIMinRevision: 9, HostID: local.HostID(), InstanceID: local.InstanceID()}, nil
	})
	out, detail, code := cli(t, "", "hosts", "--json")
	if code != 4 || string(hostRow(t, out)["compatibility"]) != `"incompatible"` || !strings.Contains(out, local.HostID()) {
		t.Fatal(code, out, detail)
	}
	if out, _, code := cli(t, "", "hosts", "--host", "mini", "--json"); code != 4 || out != "" {
		t.Fatal("expanded selection", out, code)
	}
}
