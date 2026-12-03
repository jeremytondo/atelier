package fleet

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/host"
	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/op"
	"github.com/jeremytondo/atelier/internal/rpc"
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

// TestDiscoveredBeforeEvents checks fleet.* is live before its first event
// is published, so a subscriber never sees a peer it can't then ask about.
func TestDiscoveredBeforeEvents(t *testing.T) {
	type seen struct {
		topic      string
		discovered bool
	}
	got := make(chan seen, 1)
	var f *manager
	f = newManager(Config{
		Source: func(context.Context) ([]Peer, error) {
			return []Peer{{Host: "ws1", Target: "unix://" + filepath.Join(t.TempDir(), "none.sock")}}, nil
		},
		Interval:   time.Hour,
		MinBackoff: time.Hour,
	}, func(topic string, _ any) error {
		select {
		case got <- seen{topic, f.discovered.Load()}:
		default:
		}
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	select {
	case s := <-got:
		if s.topic != TopicAdded || !s.discovered {
			t.Errorf("first event %s published with discovered = %v, want %s and true", s.topic, s.discovered, TopicAdded)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no event published")
	}
}

func TestSnapshotsAreCopies(t *testing.T) {
	f := newManager(Config{Source: noPeers}, (&recorder{}).publish)
	cached := func() Snapshot {
		seen := time.Date(2026, 12, 2, 20, 0, 0, 0, time.UTC)
		return Snapshot{
			Host: "ws1", Status: Online, Capabilities: []string{"server", "op"}, LastSeen: &seen,
			HostStatus: &host.Status{Hostname: "ws1"},
			LastEvent:  &Event{Topic: "host.changed", Time: seen, Data: json.RawMessage(`{"a":1}`)},
		}
	}
	f.peers["ws1"] = &peer{snap: cached()}

	all, _ := f.snapshots("")
	one, _ := f.snapshots("ws1")
	for _, s := range []Snapshot{all[0], one[0]} {
		s.Capabilities[0] = "changed"
		*s.LastSeen = time.Time{}
		s.HostStatus.Hostname = "changed"
		s.LastEvent.Topic = "changed"
		s.LastEvent.Data[2] = 'b'
	}
	if again, _ := f.snapshots("ws1"); !reflect.DeepEqual(again[0], cached()) {
		t.Errorf("changing a copy changed the cache: %+v", again[0])
	}
}

func TestEvent(t *testing.T) {
	rec := &recorder{}
	f := newManager(Config{Source: noPeers}, rec.publish)
	p := &peer{snap: Snapshot{Host: "ws1", Status: Online}}
	f.peers["ws1"] = p

	// An op's log line only refreshes last_seen.
	f.event(p, rpc.Event{Topic: op.Topic, Data: json.RawMessage(`{"op_id":"op_1","kind":"log","line":"hello"}`)}, nil)
	if len(rec.topics) != 0 || p.snap.LastEvent != nil || p.snap.LastSeen == nil {
		t.Errorf("after a log line: published %v, last_event %+v, last_seen %v", rec.topics, p.snap.LastEvent, p.snap.LastSeen)
	}
	// Its progress is news.
	f.event(p, rpc.Event{Topic: op.Topic, Data: json.RawMessage(`{"op_id":"op_1","kind":"progress"}`)}, nil)
	if !slices.Equal(rec.topics, []string{TopicUpdated}) || p.snap.LastEvent == nil || p.snap.LastEvent.Topic != op.Topic {
		t.Errorf("after progress: published %v, last_event %+v", rec.topics, p.snap.LastEvent)
	}

	// A host.* event and the host.status fetched after it are one update.
	f.event(p, rpc.Event{Topic: "host.changed", Data: json.RawMessage(`{}`)}, &host.Status{Hostname: "ws1"})
	if !slices.Equal(rec.topics, []string{TopicUpdated, TopicUpdated}) {
		t.Fatalf("after host.changed: published %v", rec.topics)
	}
	s := rec.data[1].(Snapshot)
	if s.LastEvent.Topic != "host.changed" || s.HostStatus == nil || s.HostStatus.Hostname != "ws1" {
		t.Errorf("fleet.peer.updated for host.changed = %+v", s)
	}
}

func TestTailscaleSource(t *testing.T) {
	st := tailscale.Status{
		BackendState: "Running",
		Self:         &tailscale.Node{DNSName: "mac.example.ts.net.", UserID: 1},
		User:         map[string]tailscale.UserProfile{"1": {ID: 1, LoginName: "me@example.com"}},
		Peer: map[string]*tailscale.Node{
			"a": {DNSName: "ws1.example.ts.net.", OS: "linux", UserID: 1, Online: true},
			"b": {DNSName: "mini.example.ts.net.", OS: "macOS", UserID: 1, Online: true},
			"c": {DNSName: "phone.example.ts.net.", OS: "iOS", UserID: 1, Online: true},
			"d": {DNSName: "ci.example.ts.net.", OS: "linux", UserID: 1, Online: true, Tags: []string{"tag:ci"}},
			"e": {DNSName: "off.example.ts.net.", OS: "linux", UserID: 1},
			"f": {DNSName: "", OS: "linux", UserID: 1, Online: true},
		},
	}
	peers, err := tailscaleSource(func(context.Context) (tailscale.Status, error) { return st, nil })(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []Peer{
		{Host: "mini", DNSName: "mini.example.ts.net", Target: "https://mini.example.ts.net:8443"},
		{Host: "ws1", DNSName: "ws1.example.ts.net", Target: "https://ws1.example.ts.net:8443"},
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
		if strings.HasPrefix(topic, "fleet") || topic == "*" {
			t.Errorf("topics includes %q, which would echo between peers", topic)
		}
	}
}
