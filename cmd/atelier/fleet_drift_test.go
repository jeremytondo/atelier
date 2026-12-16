package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jeremytondo/atelier/internal/fleet"
	"github.com/jeremytondo/atelier/internal/miseapi"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
)

func TestCompareIndependentPins(t *testing.T) {
	local, peer := fleetServer(t)
	for machine, pin := range map[*testserver.Server]string{local: "20", peer: "22"} {
		rpc.Register(machine.Registry(), rpc.Spec{Name: "tools.list", Safety: rpc.ReadOnly, Summary: "fixture"}, func(_ context.Context, p miseapi.Params) (miseapi.Inventory, error) {
			tools := []miseapi.Installed{{Name: "node", Requested: pin, Current: miseapi.Version(pin + ".1")}}
			if pin == "20" {
				tools = append(tools, miseapi.Installed{Name: "go", Requested: "1.26"})
			}
			return miseapi.Inventory{Tools: tools}, nil
		})
	}
	t.Setenv("ATELIER_SOCKET", local.Socket)
	t.Setenv("COLUMNS", "40")
	out, err, code := cli(t, "", "tools", "compare", "node", "go", "--host", "mini", "--host", "ws1")
	if code != 0 || strings.Contains(out, "air") || !strings.Contains(out, "unconfigured") || !strings.Contains(out, "missing") || !strings.Contains(out, "20.1") || !strings.Contains(out, "22.1") {
		t.Fatal(code, out, err)
	}
	out, err, code = cli(t, "", "tools", "compare", "--json")
	var report fleet.ToolComparison
	if code == 0 || json.Unmarshal([]byte(out), &report) != nil || len(report.Groups) != 4 || report.Usable != 2 || len(report.Hosts) != 3 {
		t.Fatal(code, out, err)
	}
}

func TestFleetDriftTiedLeaders(t *testing.T) {
	var members []fleet.Snapshot
	for host, version := range map[string]string{"a": "v1", "b": "v1", "c": "v2", "d": "v2", "e": "v3"} {
		members = append(members, fleet.Snapshot{ListEntry: fleet.ListEntry{Host: host, Status: fleet.Online}, AtelierVersion: version})
	}
	for host, fields := range fleet.Compare(members) {
		want := "tie"
		if host == "e" {
			want = "differs"
		}
		if fields[0].Verdict != want || fields[0].Common != "" {
			t.Errorf("%s: got %+v, want %s without a unique common version", host, fields[0], want)
		}
	}
}

func TestComparisonWrapsHostColumn(t *testing.T) {
	r := fleet.ToolComparison{Usable: 3, Groups: []fleet.Group{
		{Name: "node", Requested: "lts", Installed: "nightly", Configured: true, Count: 2, Hosts: []string{"macbook-air", "workstation"}},
		{Name: "node", Requested: "20", Installed: "20.1", Configured: true, Count: 1, Hosts: []string{"mini"}},
	}}
	for _, width := range []string{"48", "20"} {
		t.Setenv("COLUMNS", width)
		var w strings.Builder
		showComparison(&w, r, false)
		lines := strings.Split(strings.TrimSpace(w.String()), "\n")
		for _, line := range lines {
			if strings.TrimRight(line, ", ") != line || width == "20" && len(line) > 20 || len(line) > 48 {
				t.Errorf("poor wrap %q", w.String())
				break
			}
		}
		if width == "48" && (len(lines) != 4 || strings.Index(lines[0], "HOSTS") != strings.Index(lines[1], "macbook-air") || strings.Index(lines[0], "HOSTS") != strings.Index(lines[2], "workstation") || strings.Index(lines[0], "REQUEST") != strings.Index(lines[3], "20")) {
			t.Error(w.String())
		}
	}
}

func TestCompareIdenticalMultiRequestTools(t *testing.T) {
	local, peer := fleetServer(t)
	for _, machine := range []*testserver.Server{local, peer} {
		rpc.Register(machine.Registry(), rpc.Spec{Name: "tools.list", Safety: rpc.ReadOnly, Summary: "fixture"}, func(_ context.Context, p miseapi.Params) (miseapi.Inventory, error) {
			return miseapi.Inventory{Tools: []miseapi.Installed{
				{Name: "node", Requested: "20", Current: "20.1"},
				{Name: "node", Requested: "22", Current: "22.1"},
			}}, nil
		})
	}
	t.Setenv("ATELIER_SOCKET", local.Socket)
	args := []string{"tools", "compare", "node", "--host", "mini", "--host", "ws1"}
	out, detail, code := cli(t, "", args...)
	if code != 0 || !strings.Contains(out, "No differences.") || strings.Contains(out, "node") || strings.Contains(out, "HOSTS") {
		t.Fatal(code, out, detail)
	}
	out, detail, code = cli(t, "", append(args, "--all")...)
	if code != 0 || !strings.Contains(out, "20.1") || !strings.Contains(out, "22.1") {
		t.Fatal(code, out, detail)
	}
}
