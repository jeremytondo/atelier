package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jeremytondo/atelier/internal/fleet"
	"github.com/jeremytondo/atelier/internal/integrations/mise"
	"github.com/jeremytondo/atelier/internal/miseapi"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
)

func TestFleetDriftIndependentPins(t *testing.T) {
	local, peer := fleetServer(t)
	for machine, pin := range map[*testserver.Server]string{local: "20", peer: "22"} {
		rpc.Register(machine.Registry(), rpc.Spec{Name: "mise.status", Safety: rpc.ReadOnly, Summary: "fixture"}, func(_ context.Context, p miseapi.Params) (miseapi.Status, error) {
			if p.Bump || len(p.Tools) != 2 {
				return miseapi.Status{}, rpc.NewError(rpc.CodeBadRequest, "unsafe")
			}
			st := miseapi.Status{Tools: []mise.Version{{Name: "node", Current: pin + ".1", Requested: pin}, {Name: "go", Current: "1.26.1", Requested: "1.26"}}, Outdated: []miseapi.Tool{}}
			if pin == "20" {
				st.Outdated = append(st.Outdated, miseapi.Tool{Name: "go", Requested: "1.26", Current: "1.26.1", Latest: "1.26.2"})
			}
			return st, nil
		})
	}
	dst := "unix://" + local.Socket
	raw := peerPOST(t, dst, "fleet.drift", `{"tools":["node","go"]}`).Result
	var d fleet.Drift
	if json.Unmarshal(raw, &d) != nil || len(d.Peers) != 3 || d.Peers[0].Mise.State != "not_found" || d.Peers[1].Tools[0].Allowed != "" || d.Peers[2].Tools[0].Allowed != "" || d.Peers[1].Tools[1].Allowed != "1.26.2" {
		t.Fatal(string(raw))
	}
	out, err, code := cli(t, "", "-S", dst, "fleet", "drift", "hosts=mini", "hosts=ws1", "tools=node", "tools=go")
	if code != 0 || strings.Contains(out, "air") || !strings.Contains(out, "1.26.2") || !strings.Contains(out, "20.1") || !strings.Contains(out, "22.1") || len(peer.Jobs().List(""))+len(local.Jobs().List("")) != 0 {
		t.Fatalf("%d %s %s", code, out, err)
	}
	comparisons := fleet.Compare([]fleet.Snapshot{{ListEntry: fleet.ListEntry{Host: "one", Status: fleet.Online}, AtelierVersion: "v1"}, {ListEntry: fleet.ListEntry{Host: "two", Status: fleet.Online}, AtelierVersion: "v2"}, {ListEntry: fleet.ListEntry{Host: "stale", Status: fleet.Online, Stale: true}, AtelierVersion: "v1"}})
	if comparisons["one"][0].Verdict != "tie" || comparisons["stale"][0].Verdict != "missing" {
		t.Fatal(comparisons)
	}
}
