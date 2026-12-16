package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/host"
	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
)

// recorder records what a manager publishes.
type recorder struct {
	mu     sync.Mutex
	topics []string
	data   []any
}

func (r *recorder) publish(topic string, data any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.topics, r.data = append(r.topics, topic), append(r.data, data)
	return nil
}

func noPeers(context.Context) ([]Peer, error) { return nil, nil }

var discard = slog.New(slog.DiscardHandler)

// TestDiscoveredBeforeEvents checks host.list.* is live before its first event
// is published, so a subscriber never sees a peer it can't then ask about,
// and that host.list.ready comes first.
func TestDiscoveredBeforeEvents(t *testing.T) {
	type seen struct {
		topic      string
		discovered bool
	}
	got := make(chan seen, 2)
	SetTimings(t, Timings{Interval: time.Hour, MinBackoff: time.Hour, MaxBackoff: time.Hour})
	var f *manager
	f = newManager(func(context.Context) ([]Peer, error) {
		return []Peer{{Host: "ws1", Target: "unix://" + filepath.Join(t.TempDir(), "none.sock")}}, nil
	}, func(topic string, _ any) error {
		select {
		case got <- seen{topic, f.discovered.Load()}:
		default:
		}
		return nil
	}, discard)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	for i, want := range []string{TopicReady, TopicAdded} {
		select {
		case s := <-got:
			if s.topic != want || !s.discovered {
				t.Errorf("event %d %s published with discovered = %v, want %s and true", i+1, s.topic, s.discovered, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("event %d not published", i+1)
		}
	}
}

func TestSnapshotsAreCopies(t *testing.T) {
	f := newManager(noPeers, (&recorder{}).publish, discard)
	cached := func() Snapshot {
		seen := time.Date(2026, 12, 2, 20, 0, 0, 0, time.UTC)
		return Snapshot{
			ListEntry: ListEntry{Host: "ws1", Status: Online, LastSeen: &seen}, Capabilities: []string{"server", "job"},
			Commit: "3cf51890a1b2c3d4e5f60718293a4b5c6d7e8f90", Dirty: new(true),
			HostStatus: &host.Status{Hostname: "ws1"},
			LastEvent:  &Event{Topic: "host.changed", Time: seen, Data: json.RawMessage(`{"a":1}`)},
		}
	}
	f.peers["ws1"] = &peer{snap: cached()}

	all, _ := f.snapshots()
	one, _ := f.snapshot("ws1")
	for _, s := range []Snapshot{all[0], one} {
		s.Capabilities[0] = "changed"
		*s.Dirty = false
		*s.LastSeen = time.Time{}
		s.HostStatus.Hostname = "changed"
		s.LastEvent.Topic = "changed"
		s.LastEvent.Data[2] = 'b'
	}
	if again, _ := f.snapshot("ws1"); !reflect.DeepEqual(again, cached()) {
		t.Errorf("changing a copy changed the cache: %+v", again)
	}
}

func TestDirtyOfRevision(t *testing.T) {
	rec := &recorder{}
	f := newManager(noPeers, rec.publish, discard)
	p := &peer{snap: Snapshot{ListEntry: ListEntry{Host: "old", Status: Connecting}}}
	f.peers["old"] = p

	// An API rev 1 peer does not report commit or dirty: dirty stays nil and
	// is omitted from fleet JSON rather than falsely claiming false.
	f.online(p, server.Status{
		HostID: "h1", InstanceID: "i1", APIRevision: 1, AtelierVersion: "v0.3.0",
	}, nil, nil, false)
	if p.snap.Dirty != nil || p.snap.Commit != "" {
		t.Fatalf("rev 1 snapshot = commit %q dirty %v, want empty and nil", p.snap.Commit, p.snap.Dirty)
	}
	raw, err := json.Marshal(p.snap)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["dirty"]; ok {
		t.Errorf("rev 1 snapshot JSON should omit dirty, got %s", raw)
	}
	if _, ok := fields["commit"]; ok {
		t.Errorf("rev 1 snapshot JSON should omit commit, got %s", raw)
	}
}

func TestEvent(t *testing.T) {
	rec := &recorder{}
	f := newManager(noPeers, rec.publish, discard)
	p := &peer{snap: Snapshot{ListEntry: ListEntry{Host: "ws1", Status: Online}}}
	f.peers["ws1"] = p

	// A job's progress is news.
	f.event(p, rpc.Event{Topic: job.Topic, Data: json.RawMessage(`{"job_id":"job_1","kind":"progress"}`)}, nil)
	if !slices.Equal(rec.topics, []string{TopicUpdated}) || p.snap.LastEvent == nil || p.snap.LastEvent.Topic != job.Topic || p.snap.LastSeen == nil {
		t.Errorf("after progress: published %v, last_event %+v", rec.topics, p.snap.LastEvent)
	}

	// A host.* event and the host.status fetched after it are one update.
	f.event(p, rpc.Event{Topic: "host.changed", Data: json.RawMessage(`{}`)}, &host.Status{Hostname: "ws1"})
	if !slices.Equal(rec.topics, []string{TopicUpdated, TopicUpdated}) {
		t.Fatalf("after host.changed: published %v", rec.topics)
	}
	s := rec.data[1].(Snapshot)
	if s.LastEvent.Topic != "host.changed" || s.HostStatus == nil || s.HostStatus.Hostname != "ws1" {
		t.Errorf("host.list.updated for host.changed = %+v", s)
	}

	// Large data is kept as a marker.
	big := json.RawMessage(`{"line":"` + strings.Repeat("x", maxEventData) + `"}`)
	f.event(p, rpc.Event{Topic: job.Topic, Data: big}, nil)
	if want := fmt.Sprintf(`{"truncated":true,"bytes":%d}`, len(big)); string(p.snap.LastEvent.Data) != want {
		t.Errorf("last_event.data for %d bytes = %s, want %s", len(big), p.snap.LastEvent.Data, want)
	}
}

func TestFollowed(t *testing.T) {
	for topic, want := range map[string]bool{
		"job.event": true, "host.changed": true, "os.staged": true, "t3.x": true,
		"job.log": false, "host.list.updated": false, "hostile": false, "job": false, "secrets.leak": false,
	} {
		if followed(topic) != want {
			t.Errorf("followed(%q) = %v, want %v", topic, !want, want)
		}
	}
}

func TestTailscaleSource(t *testing.T) {
	st := tailscale.Status{
		BackendState: "Running",
		Self:         &tailscale.Node{DNSName: "mac.example.ts.net.", UserID: 1},
		User:         map[string]tailscale.UserProfile{"1": {ID: 1, LoginName: "me@example.com"}},
		Peer: map[string]*tailscale.Node{
			"a": {ID: "nws1", DNSName: "ws1.example.ts.net.", OS: "linux", UserID: 1, Online: true},
			"b": {ID: "nmini", DNSName: "mini.example.ts.net.", OS: "macOS", UserID: 1, Online: true},
			"c": {DNSName: "phone.example.ts.net.", OS: "iOS", UserID: 1, Online: true},
			"d": {DNSName: "ci.example.ts.net.", OS: "linux", UserID: 1, Online: true, Tags: []string{"tag:ci"}},
			"e": {ID: "noff", DNSName: "off.example.ts.net.", OS: "linux", UserID: 1},
			"f": {DNSName: "", OS: "linux", UserID: 1, Online: true},
		},
	}
	peers, err := tailscaleSource(func(context.Context) (tailscale.Status, error) { return st, nil })(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []Peer{
		{NodeID: "nmini", Host: "mini", DNSName: "mini.example.ts.net", Target: "http://mini.example.ts.net:8443"},
		{NodeID: "noff", Host: "off", DNSName: "off.example.ts.net", Target: "http://off.example.ts.net:8443", Offline: true},
		{NodeID: "nws1", Host: "ws1", DNSName: "ws1.example.ts.net", Target: "http://ws1.example.ts.net:8443"},
		{Host: "mac", DNSName: "mac.example.ts.net", Self: true},
	}
	if !slices.Equal(peers, want) {
		t.Errorf("peers = %+v, want %+v", peers, want)
	}

	for name, st := range map[string]tailscale.Status{
		"stopped":  {BackendState: "Stopped"},
		"no owner": {BackendState: "Running", Self: &tailscale.Node{UserID: 2}},
	} {
		if _, err := tailscaleSource(func(context.Context) (tailscale.Status, error) { return st, nil })(context.Background()); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestTopicsSkipFleet(t *testing.T) {
	for _, topic := range topics {
		if strings.HasPrefix(topic, "fleet") || topic == "*" || topic == "job.*" || topic == job.LogTopic {
			t.Errorf("topics includes %q, which would echo between peers", topic)
		}
	}
}

// TestServicesOfRetries asks a peer's service.list again only after a
// failure that may pass, never one that says service.* isn't there.
func TestServicesOfRetries(t *testing.T) {
	st := server.Status{APIRevision: versionsRevision}
	for _, tt := range []struct {
		err   error
		retry bool
	}{
		{rpc.NewError(rpc.CodeNotSupported, "no systemd"), false},
		{rpc.NewError(rpc.CodeNotFound, "no such method"), false},
		{rpc.NewError(rpc.CodeUnavailable, "busy"), true},
		{rpc.NewError(rpc.CodeTimeout, "slow"), true},
		{errors.New("connection reset"), true},
	} {
		services, retry := servicesOf(context.Background(), st, func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
			return nil, tt.err
		})
		if services != nil || retry != tt.retry {
			t.Errorf("after %v: %v, retry %v, want retry %v", tt.err, services, retry, tt.retry)
		}
	}
	// An older peer, or an empty list, is final.
	empty := func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{"services":[]}`), nil
	}
	if s, retry := servicesOf(context.Background(), server.Status{APIRevision: 2}, empty); s != nil || retry {
		t.Errorf("an older peer = %v, retry %v", s, retry)
	}
	if s, retry := servicesOf(context.Background(), st, empty); s != nil || retry {
		t.Errorf("an empty list = %v, retry %v", s, retry)
	}
}

func TestManagedVMDiscovery(t *testing.T) {
	st := tailscale.Status{BackendState: "Running", Self: &tailscale.Node{ID: "nSelf", UserID: 1}, User: map[string]tailscale.UserProfile{"1": {ID: 1, LoginName: "me"}}, Peer: map[string]*tailscale.Node{
		"vm":    {ID: "nVM", DNSName: "dev.example.", OS: "linux", Tags: []string{"tag:dev-vm"}, TailscaleIPs: []string{"100.64.0.2"}},
		"other": {ID: "nOther", DNSName: "other.example.", OS: "linux", Tags: []string{"tag:dev-vm"}, TailscaleIPs: []string{"100.64.0.3"}},
	}}
	policy := server.FleetPolicy{Manage: true, VMNode: "nVM", VMTag: "tag:dev-vm"}
	src := policySource(func(context.Context) (tailscale.Status, error) { return st, nil }, func() server.FleetPolicy { return policy })
	if peers, err := src(t.Context()); err != nil || len(peers) != 1 || !peers[0].Offline || peers[0].Target != "http://100.64.0.2:8443" {
		t.Fatal(peers, err)
	}
	st.Peer["vm"].Tags = append(st.Peer["vm"].Tags, "tag:other")
	if peers, _ := src(t.Context()); len(peers) > 0 {
		t.Fatal(peers)
	}
}

func TestRelayBoundsDiscovery(t *testing.T) {
	checked := false
	f := newManager(func(ctx context.Context) ([]Peer, error) {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > callTimeout {
			t.Error("relay discovery has no time limit")
		}
		checked = true
		return nil, errors.New("discovery unavailable")
	}, (&recorder{}).publish, discard)
	f.peers["ws1"] = &peer{snap: Snapshot{ListEntry: ListEntry{Host: "ws1", NodeID: "n1", Status: Online}}}
	if _, err := f.call(t.Context(), "ws1", "host.status", nil); err == nil || !checked {
		t.Fatal("relay did not reject failed discovery", err)
	}
}

func TestDirectSelectionAndReservedNames(t *testing.T) {
	st := tailscale.Status{Self: &tailscale.Node{ID: "self", DNSName: "here.test."}, Peer: map[string]*tailscale.Node{"p": {ID: "one", DNSName: "mini.test.", Online: true, TailscaleIPs: []string{"100.64.0.2"}}}}
	if p, err := direct(st, "mini"); err != nil || p.NodeID != "one" || p.Endpoint != "http://100.64.0.2:8443" {
		t.Fatal(p, err)
	}
	st.Peer["alias"] = &tailscale.Node{ID: "one", DNSName: "other.test."}
	if _, err := direct(st, "mini"); err == nil {
		t.Fatal("accepted duplicate node")
	}
	st.Peer["alias"] = &tailscale.Node{ID: "two", DNSName: "mini.test."}
	if _, err := direct(st, "mini"); err == nil {
		t.Fatal("accepted duplicate name")
	}
	f := newManager(noPeers, (&recorder{}).publish, discard)
	f.self = &Snapshot{ListEntry: ListEntry{Self: true, Host: "all"}}
	f.peers["all"] = &peer{snap: Snapshot{ListEntry: ListEntry{Host: "all"}}}
	selected, err := f.selectMembers([]string{Self})
	if err != nil || len(selected) != 1 || selected[0].Host == All || !selected[0].Self {
		t.Fatal(selected, err)
	}
}
