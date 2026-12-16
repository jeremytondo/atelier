package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/fleet"
	"github.com/jeremytondo/atelier/internal/host"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/service"
	"github.com/jeremytondo/atelier/internal/serviceapi"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
)

// serveList serves list as ts's service.list, as a server with systemd
// does: the versions a machine reports of itself.
func serveList(ts *testserver.Server, list serviceapi.List) {
	ts.AddCapability("systemd", func(context.Context) bool { return true })
	rpc.Register(ts.Registry(), rpc.Spec{Name: "service.list", Summary: "Stand-in.", Safety: rpc.ReadOnly, Capability: "systemd"},
		func(context.Context, struct{}) (serviceapi.List, error) { return list, nil })
}

func svc(name serviceapi.Name, v serviceapi.Versions, verdict *serviceapi.Verdict) serviceapi.Service {
	return serviceapi.Service{Name: name, Manager: "systemd", State: "active", Active: true, Versions: v, Verdict: verdict}
}

// TestFleetStatusVersions shows this machine beside its peer, each one's
// versions and channels, what their services need, and what differs.
func TestFleetStatusVersions(t *testing.T) {
	t.Setenv("ATELIER_SERVER", "")
	local := testserver.StartWith(t, testserver.Options{Hostname: "mini"})
	// air sorts before mini, which fleet status shows first all the same.
	air := testserver.StartWith(t, testserver.Options{Hostname: "air"})
	// The mini runs Rex's preview, and its T3 service needs repair.
	serveList(local, serviceapi.List{Services: []serviceapi.Service{
		svc(serviceapi.Atelier, serviceapi.Versions{Running: "v0.4.0", Channel: "stable"}, nil),
		svc(serviceapi.Rex, serviceapi.Versions{Running: "1.0.2-preview.1", Channel: "preview"}, nil),
		svc(serviceapi.T3, serviceapi.Versions{Running: "0.1.14-nightly.20261203.5664", Channel: "nightly"}, &serviceapi.Verdict{Status: "needs_repair"}),
	}})
	// air runs an older Rex snapshot than it has installed, and a newer
	// one is out.
	serveList(air, serviceapi.List{Services: []serviceapi.Service{
		svc(serviceapi.Atelier, serviceapi.Versions{Running: "v0.4.0", Installed: "0.4.0", NeedsRestart: new(false), Behind: new(false), Channel: "stable"}, nil),
		svc(serviceapi.Rex, serviceapi.Versions{Running: "1.0.2-snapshot.2714", Installed: "1.0.2.3099+3f2a1c9", NeedsRestart: new(true), Behind: new(true), Channel: "snapshot"}, nil),
		svc(serviceapi.T3, serviceapi.Versions{Running: "0.1.14-nightly.20261203.5664", Installed: "0.1.14-nightly.20261203.5664", NeedsRestart: new(false), Channel: "nightly"}, &serviceapi.Verdict{Status: "installed"}),
	}})
	fleet.Register(local.Server, fleet.Config{
		Source: func(context.Context) ([]fleet.Peer, error) {
			return []fleet.Peer{{Host: "air", Target: "unix://" + air.Socket}}, nil
		},
	})
	var st fleet.Inventory
	testutil.WaitFor(t, 10*time.Second, func() bool {
		raw, err := local.Registry().Call(context.Background(), "host.list", json.RawMessage(`{"include_status":true}`))
		return err == nil && json.Unmarshal(raw, &st) == nil && len(st.Hosts) == 2 &&
			st.Hosts[0].Services != nil && st.Hosts[1].Services != nil
	})
	if self := st.Hosts[1]; self.Host != "mini" || !self.Self || self.Endpoint != "local" || self.HostStatus == nil {
		t.Errorf("this machine = %+v", self)
	}

	t.Setenv("ATELIER_SOCKET", local.Socket)
	stdout, stderr, code := cli(t, "", "hosts", "--verbose")
	if code != 0 {
		t.Fatalf("fleet status: exit %d: %s", code, stderr)
	}
	lines := strings.Split(stdout, "\n")
	var versions []string
	for i, l := range lines {
		if strings.HasPrefix(l, "HOST") && strings.Contains(l, "NEEDS") {
			versions = lines[i:]
		}
	}
	if len(versions) < 4 || !strings.HasPrefix(lines[1], "mini (this machine)") {
		t.Fatalf("fleet status =\n%s", stdout)
	}
	mini, peer := strings.Join(strings.Fields(versions[1]), " "), strings.Join(strings.Fields(versions[2]), " ")
	// Two machines on two Rex channels: each differs from the other.
	if want := "mini (this machine) v0.4.0 (stable) v0.2.1 1.0.2-preview.1 (preview) ≠ 0.1.14-nightly.20261203.5664 (nightly) t3 repair"; mini != want {
		t.Errorf("mini's versions = %q, want %q", mini, want)
	}
	if want := "air v0.4.0 (stable) v0.2.1 1.0.2-snapshot.2714 (snapshot) ≠ 0.1.14-nightly.20261203.5664 (nightly) rex restart, rex update"; peer != want {
		t.Errorf("air's versions = %q, want %q", peer, want)
	}
	if !strings.Contains(stdout, "≠ differs from the rest of the fleet") {
		t.Errorf("fleet status doesn't say what ≠ means:\n%s", stdout)
	}

	// One peer, asked for alone, comes without this machine.
	stdout, _, code = cli(t, "", "--json", "hosts", "--verbose", "--host=air")
	if code != 0 || strings.Contains(stdout, `"self"`) || strings.Contains(stdout, `"mini"`) || !strings.Contains(stdout, `"needs_restart":true`) {
		t.Errorf("fleet status air --json = %d %s", code, stdout)
	}
}

// TestDrift marks the machines whose version or channel differs from the
// one most share, among those online: Rex on stable on the Air and preview
// on the mini, where workstation and vm4 follow snapshot.
func TestDrift(t *testing.T) {
	machine := func(name string, status fleet.State, core, rex, channel string) fleet.Snapshot {
		return fleet.Snapshot{
			ListEntry: fleet.ListEntry{Host: name, Status: status}, AtelierVersion: core,
			HostStatus: &host.Status{OSImageVersion: map[bool]string{true: "v0.3.0"}[name != "air" && name != "mini"]},
			Services: []serviceapi.ServiceVersions{
				{Name: serviceapi.Atelier, Versions: serviceapi.Versions{Running: core, Channel: "stable"}},
				{Name: serviceapi.Rex, Versions: serviceapi.Versions{Running: rex, Channel: channel}},
				{Name: serviceapi.T3, Versions: serviceapi.Versions{Channel: "unknown"}},
			},
		}
	}
	got := drift([]fleet.Snapshot{
		machine("air", fleet.Online, "v0.5.0", "1.0.1", "stable"),
		machine("mini", fleet.Online, "v0.5.0", "1.0.2-preview.1", "preview"),
		machine("workstation", fleet.Online, "0.5.0", "1.0.2-snapshot.3099", "snapshot"),
		machine("vm4", fleet.Online, "v0.5.0", "1.0.2-snapshot.3099", "snapshot"),
		// Offline, its last versions don't count.
		machine("old", fleet.Unreachable, "v0.1.0", "0.1.0-preview.22", "preview"),
	})
	want := map[string]map[string]bool{"air": {"rex": true}, "mini": {"rex": true}}
	if len(got) != len(want) || !got["air"]["rex"] || !got["mini"]["rex"] || len(got["air"]) != 1 || len(got["mini"]) != 1 {
		t.Errorf("drift = %v, want %v", got, want)
	}
	// A core's tag, version and mise version are one release.
	if got := drift([]fleet.Snapshot{
		machine("ws1", fleet.Online, "core/v0.5.0", "1.0.2", "stable"),
		machine("ws2", fleet.Online, "v0.5.0", "1.0.2", "stable"),
		machine("vm4", fleet.Online, "0.5.0", "1.0.2", "stable"),
	}); len(got) != 0 {
		t.Errorf("drift between core/v0.5.0, v0.5.0 and 0.5.0 = %v, want none", got)
	}
	// Rex stopped on one machine: its installed version, in mise's form,
	// isn't compared with the others' running ones.
	stopped := machine("ws2", fleet.Online, "v0.5.0", "", "snapshot")
	stopped.Services[1].Versions.Installed = "1.0.2.3099+3f2a1c9"
	if got := drift([]fleet.Snapshot{
		machine("ws1", fleet.Online, "v0.5.0", "1.0.2-snapshot.3099", "snapshot"),
		machine("vm4", fleet.Online, "v0.5.0", "1.0.2-snapshot.3099", "snapshot"),
		stopped,
	}); len(got) != 0 {
		t.Errorf("drift with a stopped Rex = %v, want none", got)
	}
	// The same everywhere, nothing's marked; unknowns don't count.
	if got := drift([]fleet.Snapshot{
		machine("a", fleet.Online, "v0.5.0", "1.0.2", "stable"),
		machine("b", fleet.Online, "v0.5.0", "1.0.2", "stable"),
		{ListEntry: fleet.ListEntry{Host: "older", Status: fleet.Online}, AtelierVersion: "v0.5.0"},
	}); len(got) != 0 {
		t.Errorf("drift = %v, want none", got)
	}
}

// TestRepairOnAPeer repairs a peer's T3 through host.call, as from
// another machine.
func TestRepairOnAPeer(t *testing.T) {
	local, ws1 := fleetServer(t)
	home := t.TempDir()
	ran := filepath.Join(home, "ran")
	status := filepath.Join(home, "status")
	build := filepath.Join(home, ".t3", "runtime", "versions", "0.1.15", "t3")
	fake := `#!/bin/sh
case "$1 $2" in
"service status") cat '` + status + `' ;;
"service install") echo "$0" >> '` + ran + `'; printf 'Status: installed · t3@0.1.15\n' > '` + status + `' ;;
esac
`
	for _, path := range []string{build, filepath.Join(home, ".local", "bin", "t3")} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(fake), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(status, []byte("Status: needs an update or repair\nNext: Run `"+build+" service install` to repair it.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	notRunning := func(context.Context) (string, error) { return "", errors.New("not running") }
	serviceapi.Register(ws1.Server, serviceapi.Config{
		Platform: service.Linux, Home: home, T3Home: filepath.Join(home, ".t3"), UID: new(1000), Runner: &fakeSystemd{},
		Versions: serviceapi.VersionProbes{Rex: notRunning, T3: notRunning},
	})

	h := "unix://" + local.Socket
	_, stderr, code := cli(t, "", "--endpoint", h, "api", "call", "host.call", `{"hosts":["ws1"],"method":"service.repair","params":{"name":"rex"}}`)
	if code != exitCode(rpc.CodeRefused) {
		t.Errorf("repairing ws1's rex = %d %s, want refused", code, stderr)
	}
	stdout, stderr, code := cli(t, "", "--endpoint", h, "api", "call", "host.call", `{"hosts":["ws1"],"method":"service.repair","params":{"name":"t3"}}`)
	var started struct {
		JobID string `json:"job_id"`
	}
	if code != 0 || json.Unmarshal([]byte(stdout), &started) != nil || started.JobID == "" {
		t.Fatalf("relayed service.repair = %d %q %q", code, stdout, stderr)
	}
	stdout, stderr, code = cli(t, "", "--endpoint", h, "--request-timeout", "30s", "api", "call", "host.call", `{"hosts":["ws1"],"method":"job.wait","params":{"job_id":"`+started.JobID+`","timeout":"20s"}}`)
	if code != 0 || !strings.Contains(stdout, `"state":"succeeded"`) || !strings.Contains(stdout, `"repaired":true`) {
		t.Fatalf("job.wait = %d %q %q", code, stdout, stderr)
	}
	// The build runs as its symlinks resolve, as a temporary directory's
	// do on macOS.
	if resolved, err := filepath.EvalSymlinks(build); err == nil {
		build = resolved
	}
	if data, _ := os.ReadFile(ran); strings.TrimSpace(string(data)) != build {
		t.Errorf("ran %q, want %s", data, build)
	}
}

// TestVersionsOffline shows an offline machine's last versions, but no
// needs: they're from when it was last seen.
func TestVersionsOffline(t *testing.T) {
	needy := []serviceapi.ServiceVersions{{Name: serviceapi.Rex, Versions: serviceapi.Versions{Running: "1.0.2-snapshot.2714", NeedsRestart: new(true), Channel: "snapshot"}}}
	var out strings.Builder
	err := printVersions(&out, []fleet.Snapshot{
		{ListEntry: fleet.ListEntry{Host: "ws1", Status: fleet.Online}, AtelierVersion: "v0.5.0", Services: needy},
		{ListEntry: fleet.ListEntry{Host: "old", Status: fleet.Unreachable}, AtelierVersion: "v0.5.0", Services: needy},
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	rows := strings.Split(out.String(), "\n")
	if len(rows) < 4 || !strings.HasSuffix(rows[2], "rex restart") || !strings.HasPrefix(rows[3], "old") || !strings.HasSuffix(rows[3], " -") {
		t.Errorf("printVersions =\n%s", out.String())
	}
}
