package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/fleet"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
)

// fleetServer runs a local server on mini whose fleet is mini and one peer,
// ws1, and waits for ws1 to come online.
func fleetServer(t *testing.T) (local, ws1 *testserver.Server) {
	t.Helper()
	t.Setenv("ATELIER_HOST", "")
	t.Setenv("ATELIER_SOCKET", "")
	local = testserver.StartWith(t, testserver.Options{Hostname: "mini"})
	ws1 = testserver.StartWith(t, testserver.Options{Hostname: "ws1"})
	fleet.Register(local.Server, fleet.Config{
		Source: func(context.Context) ([]fleet.Peer, error) {
			return []fleet.Peer{{Host: "ws1", Target: "unix://" + ws1.Socket}}, nil
		},
	})
	testutil.WaitFor(t, 10*time.Second, func() bool {
		raw, err := local.Registry().Call(context.Background(), "fleet.list", nil)
		var list fleet.List
		return err == nil && json.Unmarshal(raw, &list) == nil && len(list.Peers) == 2 && list.Peers[1].Host == "ws1" && list.Peers[1].Status == fleet.Online
	})
	return local, ws1
}

func TestFleetCommands(t *testing.T) {
	local, _ := fleetServer(t)
	host := "unix://" + local.Socket

	// This machine comes first, marked, though ws1 sorts first.
	stdout, stderr, code := cli(t, "", "-H", host, "fleet", "list")
	lines := strings.Split(stdout, "\n")
	if code != 0 || len(lines) < 3 || !strings.HasPrefix(lines[0], "HOST") ||
		!strings.HasPrefix(lines[1], "mini (this machine)") || !strings.Contains(lines[1], "online") || !strings.Contains(lines[1], "local") ||
		!strings.HasPrefix(lines[2], "ws1 ") || !strings.Contains(lines[2], "online") {
		t.Errorf("fleet list = %d %q %q", code, stdout, stderr)
	}
	stdout, _, code = cli(t, "", "-H", host, "fleet", "list", "--json")
	var list fleet.List
	if code != 0 {
		t.Fatalf("fleet list --json: exit %d", code)
	}
	oneLine(t, stdout, &list)
	if len(list.Peers) != 2 || list.Peers[0].Host != "mini" || !list.Peers[0].Self || list.Peers[1].Self {
		t.Errorf("fleet list --json = %s", stdout)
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
	if code != 0 || !strings.Contains(stdout, testRole()) || !strings.HasPrefix(strings.Split(stdout, "\n")[1], "mini (this machine)") {
		t.Errorf("fleet status = %d %q", code, stdout)
	}
	// This machine, asked for alone, is marked too.
	stdout, _, code = cli(t, "", "-H", host, "fleet", "status", "mini")
	if rows := strings.Split(stdout, "\n"); code != 0 || len(rows) < 3 || !strings.HasPrefix(rows[1], "mini (this machine)") || strings.Contains(stdout, "ws1") {
		t.Errorf("fleet status mini = %d %q", code, stdout)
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
	// Called through the fleet, this machine answers as atelier api call
	// would.
	stdout, stderr, code = cli(t, "", "-H", host, "fleet", "call", "mini", "server.whoami")
	if code != 0 {
		t.Fatalf("fleet call mini: exit %d: %s", code, stderr)
	}
	oneLine(t, stdout, &who)
	if who.Host != "mini" {
		t.Errorf("fleet call mini server.whoami = %s", stdout)
	}
	if _, stderr, code = cli(t, "", "-H", host, "fleet", "call", "mini", "fleet.call", `{"host":"ws1","method":"server.ping"}`); code != exitCode(rpc.CodeRefused) {
		t.Errorf("fleet call mini fleet.call = %d %q, want refused", code, stderr)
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
