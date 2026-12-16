package fleet_test

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/fleet"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/serviceapi"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
	"github.com/jeremytondo/atelier/internal/version"
)

var updateFixtures = flag.Bool("update", false, "rewrite mac/Tests/Fixtures/fleet from what real servers send")

// fixtureDir holds the fleet JSON that Atelier.app's tests decode, the
// shapes its fleet menu reads from host.list and host.list.* events.
var fixtureDir = filepath.Join("..", "..", "mac", "Tests", "Fixtures", "fleet")

// TestMacFixtures checks the app's fleet fixtures are what a real server
// sends: mac follows real peers, and itself, and the test subscribes to
// host.list.* over /ws, reads host.list, then changes the fleet and keeps one
// event of each kind. IDs, times and temporary paths are made repeatable, and so is
// what depends on the machine the test runs on. go test -run
// TestMacFixtures -update rewrites them.
func TestMacFixtures(t *testing.T) {
	ws1Build := func() version.Info {
		return version.Info{Version: "v0.4.0", Commit: "3cf51890a1b2c3d4e5f60718293a4b5c6d7e8f90", Dirty: false}
	}
	ws3Build := func() version.Info {
		return version.Info{Version: "v0.4.0", Commit: "3cf51890a1b2c3d4e5f60718293a4b5c6d7e8f90", Dirty: true}
	}
	ws1 := testserver.StartWith(t, testserver.Options{Hostname: "ws1", Build: ws1Build})
	withServices(ws1)
	// Nothing listens at ws2's socket, so it's unreachable.
	gone := testutil.SocketDir(t)
	ws2 := fleet.Peer{Host: "ws2", DNSName: "ws2.example.ts.net", Target: "unix://" + filepath.Join(gone, "server.sock")}
	h := newHarness(t, peerOf("ws1", ws1), ws2)
	h.waitPeer("ws1", online)
	if err := ws1.Publish("job.event", map[string]string{"job_id": "job_01J", "state": "done"}); err != nil {
		t.Fatal(err)
	}
	h.waitPeer("ws1", func(s fleet.Snapshot) bool { return online(s) && s.LastEvent != nil })
	h.waitPeer("ws2", func(s fleet.Snapshot) bool { return s.Status == fleet.Unreachable })
	// mac's own server.status lists fleet once it's live.
	h.waitPeer("mac", func(s fleet.Snapshot) bool { return s.Self && slices.Contains(s.Capabilities, "fleet") })

	// As the app does: subscribe, then read the snapshot.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, err := h.client.Subscribe(ctx, []string{"host.list.*"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stream.Close() })
	raw, err := h.call("host.list", fleet.ListParams{IncludeStatus: true})
	if err != nil {
		t.Fatal(err)
	}
	var status fleet.Inventory
	if err := json.Unmarshal(raw, &status); err != nil {
		t.Fatal(err)
	}

	// next skips events until one on topic for host satisfies ok.
	next := func(topic, host string, ok func(fleet.Snapshot) bool) rpc.Event {
		t.Helper()
		for {
			ev, err := stream.Next(ctx)
			if err != nil {
				t.Fatalf("waiting for %s of %s: %v", topic, host, err)
			}
			if ev.Topic != topic {
				continue
			}
			if topic == fleet.TopicRestarted {
				var r fleet.Restarted
				if err := json.Unmarshal(ev.Data, &r); err != nil {
					t.Fatal(err)
				}
				if r.Host == host {
					return ev
				}
			} else if s := snapshotOf(t, ev.Data); s.Host == host && ok(s) {
				return ev
			}
		}
	}
	anything := func(fleet.Snapshot) bool { return true }
	unreachable := func(s fleet.Snapshot) bool { return s.Status == fleet.Unreachable }

	var events []rpc.Event
	// ws3 joins, and comes online.
	ws3 := testserver.StartWith(t, testserver.Options{Hostname: "ws3", Build: ws3Build})
	h.src.set(nil, peerOf("ws1", ws1), ws2, peerOf("ws3", ws3))
	events = append(events, next(fleet.TopicAdded, "ws3", anything), next(fleet.TopicUpdated, "ws3", online))
	// ws1 goes, and comes back as a new instance.
	ws1.Stop(t)
	next(fleet.TopicUpdated, "ws1", unreachable)
	withServices(testserver.StartWith(t, testserver.Options{Dir: ws1.Dir, Hostname: "ws1", Build: ws1Build}))
	events = append(events, next(fleet.TopicRestarted, "ws1", anything), next(fleet.TopicUpdated, "ws1", online))
	// ws2 leaves.
	h.src.set(nil, peerOf("ws1", ws1), peerOf("ws3", ws3))
	events = append(events, next(fleet.TopicRemoved, "ws2", anything))
	// mac's own T3 service comes to need repair.
	if err := h.mac.Publish(serviceapi.TopicVersions, serviceapi.VersionsEvent{Services: serviceapi.VersionsOf(fixtureServices)}); err != nil {
		t.Fatal(err)
	}
	events = append(events, next(fleet.TopicUpdated, "mac", func(s fleet.Snapshot) bool { return s.Self && len(s.Services) == 3 }))

	n := fixtureNormalizer{
		ids:   map[string]string{},
		paths: strings.NewReplacer(ws1.Dir+"/", "/run/ws1/", gone+"/", "/run/ws2/", ws3.Dir+"/", "/run/ws3/"),
	}
	for i := range status.Hosts {
		status.Hosts[i] = n.snapshot(status.Hosts[i])
	}
	notifications := make([]rpc.EventNotification, len(events))
	for i, ev := range events {
		notifications[i] = rpc.EventNotification{JSONRPC: "2.0", Method: rpc.EventMethod, Params: n.event(t, ev, i+1)}
	}

	for name, v := range map[string]any{
		// host.list's result, read after subscribing.
		"status.json": status,
		// The subscription's events after it, in order: ws3 added, ws3
		// online, ws1 restarted, ws1's new snapshot, ws2 removed, and mac's
		// own snapshot with its T3 service needing repair.
		"events.json": notifications,
	} {
		want, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, '\n')
		path := filepath.Join(fixtureDir, name)
		if *updateFixtures {
			if err := os.WriteFile(path, want, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%v; go test ./internal/fleet -run TestMacFixtures -update writes it", err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s differs from what the server sends; go test ./internal/fleet -run TestMacFixtures -update rewrites it\ngot:\n%s\nwant:\n%s", path, got, want)
		}
	}
}

// fixtureServices is what ws1's service.list says: Rex needs a restart and
// is behind, and T3's service needs repair.
var fixtureServices = serviceapi.List{Services: []serviceapi.Service{
	{Name: serviceapi.Atelier, Manager: "systemd", Unit: "atelier.service", State: "active", Active: true,
		Versions: serviceapi.Versions{Running: "v0.4.0", Installed: "0.4.0", NeedsRestart: new(false), Behind: new(false), Channel: "stable", CheckedAt: time.Date(2026, 12, 2, 19, 0, 0, 0, time.UTC)}},
	{Name: serviceapi.Rex, Manager: "systemd", Unit: "rex.service", State: "active", Active: true,
		Versions: serviceapi.Versions{Running: "1.0.2-snapshot.2714", Installed: "1.0.2.3099+3f2a1c9", NeedsRestart: new(true), Behind: new(true), Latest: "1.0.2.3120+9b0e4d2", Channel: "snapshot", CheckedAt: time.Date(2026, 12, 2, 19, 0, 0, 0, time.UTC)}},
	{Name: serviceapi.T3, Manager: "systemd", Unit: "t3code.service", State: "active", Active: true,
		Versions: serviceapi.Versions{Running: "0.1.14-nightly.20261203.5664", Channel: "nightly"},
		Verdict:  &serviceapi.Verdict{Status: "needs_repair", Detail: "Status: needs an update or repair"}},
}}

// withServices serves fixtureServices as ts's service.list, as a server
// with systemd does.
func withServices(ts *testserver.Server) {
	ts.AddCapability("systemd", func(context.Context) bool { return true })
	rpc.Register(ts.Registry(), rpc.Spec{Name: "service.list", Summary: "Stand-in.", Safety: rpc.ReadOnly, Capability: "systemd"},
		func(context.Context, struct{}) (serviceapi.List, error) { return fixtureServices, nil })
}

// fixtureNormalizer makes what real servers sent repeatable: each ID
// becomes a fixed stand-in, numbered in the order first seen, so equal ones
// stay equal; each time becomes the next second, as two can be equal by
// chance; temporary paths become fixed ones; and what depends on the
// machine running the test becomes linux/amd64.
type fixtureNormalizer struct {
	ids   map[string]string
	times int
	paths *strings.Replacer
}

func (n *fixtureNormalizer) id(s string) string {
	if s == "" {
		return ""
	}
	if v, ok := n.ids[s]; ok {
		return v
	}
	v := fmt.Sprintf("00000000-0000-4000-8000-%012d", len(n.ids)+1)
	n.ids[s] = v
	return v
}

// time keeps Go's nanoseconds, which the app has to read.
func (n *fixtureNormalizer) time(time.Time) time.Time {
	n.times++
	return time.Date(2026, 12, 2, 20, 0, n.times-1, 123456789, time.UTC)
}

func (n *fixtureNormalizer) snapshot(s fleet.Snapshot) fleet.Snapshot {
	s.Endpoint, s.LastError = n.paths.Replace(s.Endpoint), n.paths.Replace(s.LastError)
	s.InstanceID, s.HostID = n.id(s.InstanceID), n.id(s.HostID)
	if s.LastSeen != nil {
		at := n.time(*s.LastSeen)
		s.LastSeen = &at
	}
	if s.HostStatus != nil {
		hs := *s.HostStatus
		hs.HostID, hs.OS, hs.Arch, hs.Role = n.id(hs.HostID), "linux", "amd64", "workstation"
		s.HostStatus = &hs
	}
	if s.LastEvent != nil {
		ev := *s.LastEvent
		ev.Time = n.time(ev.Time)
		s.LastEvent = &ev
	}
	return s
}

// event is ev normalized as the seq'th event of its subscription.
func (n *fixtureNormalizer) event(t *testing.T, ev rpc.Event, seq int) rpc.Event {
	t.Helper()
	var data any
	if ev.Topic == fleet.TopicRestarted {
		var r fleet.Restarted
		if err := json.Unmarshal(ev.Data, &r); err != nil {
			t.Fatal(err)
		}
		r.PreviousInstanceID, r.InstanceID = n.id(r.PreviousInstanceID), n.id(r.InstanceID)
		data = r
	} else {
		data = n.snapshot(snapshotOf(t, ev.Data))
	}
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	ev.SubscriptionID, ev.Seq, ev.Time, ev.Data = "sub_fixture", uint64(seq), n.time(ev.Time), raw
	return ev
}

// TestServicesFollowEvents keeps a peer's services' versions from its
// service.list when it comes online, then from each service.versions event
// it sends, without asking it again.
func TestServicesFollowEvents(t *testing.T) {
	ws1 := testserver.StartWith(t, testserver.Options{Hostname: "ws1"})
	withServices(ws1)
	h := newHarness(t, peerOf("ws1", ws1))
	h.waitPeer("ws1", func(s fleet.Snapshot) bool {
		return online(s) && len(s.Services) == 3 && s.Services[2].Verdict != nil && s.Services[2].Verdict.Status == "needs_repair"
	})
	repaired := serviceapi.VersionsOf(fixtureServices)
	repaired[2].Verdict = &serviceapi.Verdict{Status: "installed", Version: "0.1.15"}
	if err := ws1.Publish(serviceapi.TopicVersions, serviceapi.VersionsEvent{Services: repaired}); err != nil {
		t.Fatal(err)
	}
	h.waitPeer("ws1", func(s fleet.Snapshot) bool {
		return len(s.Services) == 3 && s.Services[2].Verdict != nil && s.Services[2].Verdict.Status == "installed" &&
			s.LastEvent != nil && s.LastEvent.Topic == serviceapi.TopicVersions
	})
}
