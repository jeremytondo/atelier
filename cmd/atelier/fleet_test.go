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

// fleetServer runs a local server on mini whose fleet is mini and two
// peers, air, which sorts before it, and ws1, and waits for them all.
func fleetServer(t *testing.T) (local, ws1 *testserver.Server) {
	t.Helper()
	t.Setenv("ATELIER_SERVER", "")
	t.Setenv("ATELIER_SOCKET", "")
	local = testserver.StartWith(t, testserver.Options{Hostname: "mini"})
	air := testserver.StartWith(t, testserver.Options{Hostname: "air"})
	ws1 = testserver.StartWith(t, testserver.Options{Hostname: "ws1"})
	fleet.Register(local.Server, fleet.Config{
		Source: func(context.Context) ([]fleet.Peer, error) {
			return []fleet.Peer{{Host: "air", Target: "unix://" + air.Socket}, {Host: "ws1", Target: "unix://" + ws1.Socket}}, nil
		},
	})
	testutil.WaitFor(t, 10*time.Second, func() bool {
		raw, err := local.Registry().Call(context.Background(), "fleet.list", nil)
		var list fleet.List
		if err != nil || json.Unmarshal(raw, &list) != nil || len(list.Peers) != 3 {
			return false
		}
		for _, p := range list.Peers {
			if p.Status != fleet.Online {
				return false
			}
		}
		return true
	})
	return local, ws1
}

func TestFleetCommands(t *testing.T) {
	local, _ := fleetServer(t)
	host := "unix://" + local.Socket

	// This machine comes first, marked, though air sorts before it; the
	// peers follow in order.
	stdout, stderr, code := cli(t, "", "-S", host, "fleet", "list")
	lines := strings.Split(stdout, "\n")
	if code != 0 || len(lines) < 4 || !strings.HasPrefix(lines[0], "HOST") ||
		!strings.HasPrefix(lines[1], "mini (this machine)") || !strings.Contains(lines[1], "online") || !strings.Contains(lines[1], "local") ||
		!strings.HasPrefix(lines[2], "air ") || !strings.HasPrefix(lines[3], "ws1 ") || !strings.Contains(lines[3], "online") {
		t.Errorf("fleet list = %d %q %q", code, stdout, stderr)
	}
	// The API sorts by host alone, with this machine flagged.
	stdout, _, code = cli(t, "", "-S", host, "fleet", "list", "--json")
	var list fleet.List
	if code != 0 {
		t.Fatalf("fleet list --json: exit %d", code)
	}
	oneLine(t, stdout, &list)
	if len(list.Peers) != 3 || list.Peers[0].Host != "air" || list.Peers[0].Self || list.Peers[1].Host != "mini" || !list.Peers[1].Self || list.Peers[2].Self {
		t.Errorf("fleet list --json = %s", stdout)
	}

	stdout, stderr, code = cli(t, "", "-S", host, "fleet", "status", "hosts=ws1", "--json")
	var st fleet.Status
	if code != 0 {
		t.Fatalf("fleet status --json: exit %d: %s", code, stderr)
	}
	oneLine(t, stdout, &st)
	if len(st.Peers) != 1 || st.Peers[0].Host != "ws1" || st.Peers[0].HostStatus == nil || st.Peers[0].HostStatus.Hostname != "ws1" {
		t.Errorf("fleet status --json = %s", stdout)
	}
	stdout, _, code = cli(t, "", "-S", host, "fleet", "status")
	if rows := strings.Split(stdout, "\n"); code != 0 || !strings.Contains(stdout, testRole()) || len(rows) < 3 ||
		!strings.HasPrefix(rows[1], "mini (this machine)") || !strings.HasPrefix(rows[2], "air ") {
		t.Errorf("fleet status = %d %q", code, stdout)
	}
	// This machine, asked for alone, is marked too.
	stdout, _, code = cli(t, "", "-S", host, "fleet", "status", "hosts=mini")
	if rows := strings.Split(stdout, "\n"); code != 0 || len(rows) < 3 || !strings.HasPrefix(rows[1], "mini (this machine)") || strings.Contains(stdout, "ws1") {
		t.Errorf("fleet status mini = %d %q", code, stdout)
	}
	if _, stderr, code = cli(t, "", "-S", host, "fleet", "status", "hosts=nope"); code != 0 {
		t.Errorf("fleet status nope = %d %q, want an unknown row", code, stderr)
	}

	stdout, stderr, code = cli(t, "", "-S", host, "fleet", "call", "ws1", "server.whoami")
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
	stdout, stderr, code = cli(t, "", "-S", host, "fleet", "call", "mini", "server.whoami")
	if code != 0 {
		t.Fatalf("fleet call mini: exit %d: %s", code, stderr)
	}
	oneLine(t, stdout, &who)
	if who.Host != "mini" {
		t.Errorf("fleet call mini server.whoami = %s", stdout)
	}
	if _, stderr, code = cli(t, "", "-S", host, "fleet", "call", "mini", "fleet.call", `{"host":"ws1","method":"server.ping"}`); code != exitCode(rpc.CodeRefused) {
		t.Errorf("fleet call mini fleet.call = %d %q, want refused", code, stderr)
	}
	stdout, _, code = cli(t, `{"method": "server.ping"}`, "-S", host, "fleet", "call", "ws1", "help.method", "-")
	if code != 0 || !strings.Contains(stdout, `"name":"server.ping"`) {
		t.Errorf("fleet call with params on stdin = %d %q", code, stdout)
	}

	// The peer's error exits with its code.
	_, stderr, code = cli(t, "", "-S", host, "--json", "fleet", "call", "ws1", "server.ping", `{"x": 1}`)
	if code != exitCode(rpc.CodeBadRequest) || !strings.Contains(stderr, `"field":"x"`) {
		t.Errorf("fleet call with a bad param = %d %q", code, stderr)
	}
	if _, _, code = cli(t, "", "-S", host, "fleet", "call", "ws1"); code != exitCode(rpc.CodeBadRequest) {
		t.Errorf("fleet call without a method = %d, want bad_request", code)
	}
}

// TestMemberName marks the server's own machine as this machine only when
// the server is this machine's, over a local socket; a server -S names on
// the tailnet is marked as the server.
func TestMemberName(t *testing.T) {
	self, peer := fleet.ListEntry{Host: "box", Self: true}, fleet.ListEntry{Host: "air"}
	for _, tt := range []struct {
		host, env, self, peer string
	}{
		{"", "", "box (this machine)", "air"},
		{"local", "ws1", "box (this machine)", "air"},
		{"unix:///run/user/1000/atelier/server.sock", "", "box (this machine)", "air"},
		{"ws1", "", "box (server)", "air"},
		{"", "ws1", "box (server)", "air"},
		{"http://ws1.tailnet.ts.net:8443", "", "box (server)", "air"},
	} {
		t.Setenv("ATELIER_SERVER", tt.env)
		g := &globalFlags{server: tt.host}
		if err := g.selectServer(newRootCmd(nil), nil); err != nil {
			t.Fatal(err)
		}
		if got := memberName(self, g.remote()); got != tt.self {
			t.Errorf("-S %q, ATELIER_SERVER %q: this machine is %q, want %q", tt.host, tt.env, got, tt.self)
		}
		if got := memberName(peer, g.remote()); got != tt.peer {
			t.Errorf("-S %q, ATELIER_SERVER %q: a peer is %q, want %q", tt.host, tt.env, got, tt.peer)
		}
	}
}

func TestCompiledFleetCache(t *testing.T) {
	local, _ := fleetServer(t)
	run := compiledCLI(t, local.Socket)
	local.AddCapability("unrelated", func(ctx context.Context) bool { <-ctx.Done(); return false })
	for _, verb := range []string{"list", "status"} {
		out, stderr, code := run(t, "--timeout=1s", "fleet", verb, "hosts=ws1", "--json")
		var result fleet.List
		if code != 0 || json.Unmarshal([]byte(out), &result) != nil || len(result.Peers) != 1 || result.Peers[0].Host != "ws1" {
			t.Errorf("%s got %d %s %s", verb, code, out, stderr)
		}
	}
}

func TestFleetCacheRejectsOldServer(t *testing.T) {
	local, _ := fleetServer(t)
	local.Registry().Remove("server.ping")
	rpc.Register(local.Registry(), rpc.Spec{Name: "server.ping", Summary: "old ping", Safety: rpc.ReadOnly}, func(context.Context, struct{}) (struct {
		Pong bool `json:"pong"`
	}, error) {
		return struct {
			Pong bool `json:"pong"`
		}{true}, nil
	})
	for _, verb := range []string{"list", "status"} {
		out, stderr, code := cli(t, "", "-S", "unix://"+local.Socket, "fleet", verb, "hosts=ws1")
		if code != exitCode(rpc.CodeNotSupported) || out != "" || !strings.Contains(stderr, "compatible API") {
			t.Fatal(verb, code, out, stderr)
		}
	}
}
