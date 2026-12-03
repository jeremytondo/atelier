package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/fleet"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
)

// fleetServer runs a local server whose fleet is one peer, ws1, and waits
// for it to come online.
func fleetServer(t *testing.T) (local, ws1 *testserver.Server) {
	t.Helper()
	local = startServer(t)
	ws1 = testserver.StartWith(t, testserver.Options{Hostname: "ws1"})
	fleet.Register(local.Server, fleet.Config{
		Source: func(context.Context) ([]fleet.Peer, error) {
			return []fleet.Peer{{Host: "ws1", Target: "unix://" + ws1.Socket}}, nil
		},
		Interval:   20 * time.Millisecond,
		MinBackoff: 10 * time.Millisecond,
	})
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := local.Registry().Call(context.Background(), "fleet.list", nil)
		var list fleet.List
		if err == nil && json.Unmarshal(raw, &list) == nil && len(list.Peers) == 1 && list.Peers[0].Status == fleet.Online {
			return local, ws1
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("ws1 never came online")
	return nil, nil
}

func TestFleetCommands(t *testing.T) {
	local, _ := fleetServer(t)
	host := "unix://" + local.Socket

	stdout, stderr, code := cli(t, "", "-H", host, "fleet", "list")
	if code != 0 || !strings.Contains(stdout, "HOST") || !strings.Contains(stdout, "ws1") || !strings.Contains(stdout, "online") {
		t.Errorf("fleet list = %d %q %q", code, stdout, stderr)
	}

	stdout, stderr, code = cli(t, "", "-H", host, "fleet", "status", "ws1", "--json")
	var st fleet.Status
	if code != 0 {
		t.Fatalf("fleet status --json: exit %d: %s", code, stderr)
	}
	oneLine(t, stdout, &st)
	if len(st.Peers) != 1 || st.Peers[0].Host != "ws1" || st.Peers[0].HostStatus == nil || st.Peers[0].HostStatus.Hostname != "ws1" {
		t.Errorf("fleet status --json = %s", stdout)
	}
	stdout, _, code = cli(t, "", "-H", host, "fleet", "status")
	if code != 0 || !strings.Contains(stdout, "workstation") {
		t.Errorf("fleet status = %d %q", code, stdout)
	}
	if _, stderr, code = cli(t, "", "-H", host, "fleet", "status", "nope"); code != exitCode(rpc.CodeNotFound) {
		t.Errorf("fleet status nope = %d %q, want not_found", code, stderr)
	}

	stdout, stderr, code = cli(t, "", "-H", host, "fleet", "call", "ws1", "server.whoami")
	var who struct {
		Host string `json:"host"`
	}
	if code != 0 {
		t.Fatalf("fleet call: exit %d: %s", code, stderr)
	}
	oneLine(t, stdout, &who)
	if who.Host != "ws1" {
		t.Errorf("fleet call ws1 server.whoami = %s", stdout)
	}
	stdout, _, code = cli(t, `{"method": "server.ping"}`, "-H", host, "fleet", "call", "ws1", "help.method", "-")
	if code != 0 || !strings.Contains(stdout, `"name":"server.ping"`) {
		t.Errorf("fleet call with params on stdin = %d %q", code, stdout)
	}

	// The peer's error exits with its code.
	_, stderr, code = cli(t, "", "-H", host, "--json", "fleet", "call", "ws1", "server.ping", `{"x": 1}`)
	if code != exitCode(rpc.CodeBadRequest) || !strings.Contains(stderr, `"field":"x"`) {
		t.Errorf("fleet call with a bad param = %d %q", code, stderr)
	}
	if _, _, code = cli(t, "", "-H", host, "fleet", "call", "ws1"); code != exitCode(rpc.CodeBadRequest) {
		t.Errorf("fleet call without a method = %d, want bad_request", code)
	}
}
