package fleet_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/fleet"

	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/miseapi"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/serviceapi"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testclient"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
	"github.com/jeremytondo/atelier/internal/version"
	"github.com/jeremytondo/atelier/mac"
)

const owner = "me@example.com"

// tailnet is a Tailscale status that has owner own this machine, mac.
func tailnet(context.Context) (tailscale.Status, error) {
	return tailscale.Status{
		BackendState: "Running",
		Self:         &tailscale.Node{ID: "nMAC", DNSName: "mac.example.ts.net.", TailscaleIPs: []string{"100.64.0.1"}, UserID: 1},
		User:         map[string]tailscale.UserProfile{"1": {ID: 1, LoginName: owner}},
	}, nil
}

// fromWS1 is what `tailscale whois` says of every tailnet connection: it's
// from owner's other machine, ws1.
func fromWS1(context.Context, netip.Addr) (tailscale.WhoIs, error) {
	return tailscale.WhoIs{
		Node:        &tailscale.WhoIsNode{StableID: "nWS1", Name: "ws1.example.ts.net.", User: 1},
		UserProfile: &tailscale.UserProfile{ID: 1, LoginName: owner},
	}, nil
}

// source is a Source the test controls.
type source struct {
	mu    sync.Mutex
	peers []fleet.Peer
	err   error
}

func (s *source) set(err error, peers ...fleet.Peer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.peers, s.err = peers, err
}

func (s *source) find(context.Context) ([]fleet.Peer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.peers), s.err
}

func peerOf(name string, ts *testserver.Server) fleet.Peer {
	return fleet.Peer{Host: name, DNSName: name + ".example.ts.net", Target: "unix://" + ts.Socket}
}

// harness is a local server, mac, following its peers, and itself.
type harness struct {
	t      *testing.T
	mac    *testserver.Server
	src    *source
	client *client.Client
	events *client.Stream
}

// newHarness starts mac, subscribes to its host.list.* events, then has it
// follow what src finds.
func newHarness(t *testing.T, peers ...fleet.Peer) *harness {
	t.Helper()
	return newHarnessWith(t, fast, peers...)
}

// fast are the fleet's timings in most tests.
var fast = fleet.Timings{
	Interval:    20 * time.Millisecond,
	Heartbeat:   50 * time.Millisecond,
	CallTimeout: 2 * time.Second,
	MinBackoff:  10 * time.Millisecond,
	MaxBackoff:  50 * time.Millisecond,
}

// newHarnessWith is newHarness with the fleet's timings tm.
func newHarnessWith(t *testing.T, tm fleet.Timings, peers ...fleet.Peer) *harness {
	t.Helper()
	return newHarnessFor(t, tm, testserver.Options{Hostname: "mac", Tailscale: tailnet}, nil, peers...)
}

// newHarnessFor is newHarnessWith with mac started with opts, and setup
// run on it before it follows its fleet.
func newHarnessFor(t *testing.T, tm fleet.Timings, opts testserver.Options, setup func(*testserver.Server), peers ...fleet.Peer) *harness {
	t.Helper()
	fleet.SetTimings(t, tm)
	h := &harness{t: t, src: &source{}}
	h.src.set(nil, peers...)
	opts.WhoIs = fromWS1
	h.mac = testserver.StartWith(t, opts)
	if setup != nil {
		setup(h.mac)
	}
	target, err := client.Resolve(context.Background(), "unix://"+h.mac.Socket)
	if err != nil {
		t.Fatal(err)
	}
	h.client = client.New(target)
	t.Cleanup(h.client.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if h.events, err = h.client.Subscribe(ctx, []string{"host.list.*"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.events.Close() })
	fleet.Register(h.mac.Server, fleet.Config{Source: h.src.find})
	return h
}

func (h *harness) call(method string, params any) (json.RawMessage, error) {
	h.t.Helper()
	data, err := json.Marshal(params)
	if err != nil {
		h.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return h.client.Call(ctx, method, data)
}

func (h *harness) status() []fleet.Snapshot {
	h.t.Helper()
	raw, err := h.call("host.list", fleet.ListParams{IncludeStatus: true})
	if err != nil {
		h.t.Fatalf("host.list: %v", err)
	}
	var st fleet.Inventory
	if err := json.Unmarshal(raw, &st); err != nil {
		h.t.Fatal(err)
	}
	return st.Hosts
}

// waitPeer waits until host.list reports the peer named host so that
// ok holds, and returns its snapshot.
func (h *harness) waitPeer(host string, ok func(fleet.Snapshot) bool) fleet.Snapshot {
	h.t.Helper()
	var got fleet.Snapshot
	testutil.WaitFor(h.t, 10*time.Second, func() bool {
		raw, err := h.call("host.list", fleet.ListParams{IncludeStatus: true})
		if err != nil {
			return false
		}
		var st fleet.Inventory
		if err := json.Unmarshal(raw, &st); err != nil {
			h.t.Fatal(err)
		}
		for _, s := range st.Hosts {
			if s.Host == host && ok(s) {
				got = s
				return true
			}
		}
		return false
	})
	return got
}

func online(s fleet.Snapshot) bool { return s.Status == fleet.Online }

func hostsOf(snaps []fleet.Snapshot) []string {
	hosts := []string{}
	for _, s := range snaps {
		hosts = append(hosts, s.Host)
	}
	return hosts
}

// waitEvent reads mac's fleet events until one on topic satisfies ok.
func (h *harness) waitEvent(topic string, ok func(json.RawMessage) bool) json.RawMessage {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		ev, err := h.events.Next(ctx)
		if err != nil {
			h.t.Fatalf("waiting for %s: %v", topic, err)
		}
		if ev.Topic == topic && ok(ev.Data) {
			return ev.Data
		}
	}
}

func snapshotOf(t *testing.T, data json.RawMessage) fleet.Snapshot {
	t.Helper()
	var s fleet.Snapshot
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func serverStatus(t *testing.T, ts *testserver.Server) server.Status {
	t.Helper()
	raw, err := ts.Registry().Call(context.Background(), "server.status", nil)
	if err != nil {
		t.Fatal(err)
	}
	var st server.Status
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

func codeOf(t *testing.T, err error) rpc.ErrorCode {
	t.Helper()
	var e *rpc.Error
	if !errors.As(err, &e) {
		t.Fatalf("error %v isn't an *rpc.Error", err)
	}
	return e.Data.Code
}

func TestHydration(t *testing.T) {
	const (
		ws1Commit = "3cf51890a1b2c3d4e5f60718293a4b5c6d7e8f90"
		vm1Commit = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	)
	ws1 := testserver.StartWith(t, testserver.Options{
		Hostname: "ws1",
		Build:    func() version.Info { return version.Info{Version: "v0.4.0", Commit: ws1Commit, Dirty: false} },
	})
	vm1 := testserver.StartWith(t, testserver.Options{
		Hostname: "vm1",
		Build:    func() version.Info { return version.Info{Version: "v0.4.0", Commit: vm1Commit, Dirty: true} },
	})
	h := newHarness(t, peerOf("ws1", ws1), peerOf("vm1", vm1))

	for name, ts := range map[string]*testserver.Server{"ws1": ws1, "vm1": vm1} {
		want := serverStatus(t, ts)
		s := h.waitPeer(name, online)
		if s.HostID != want.HostID || s.InstanceID != want.InstanceID || s.APIRevision != want.APIRevision || s.AtelierVersion != "v0.4.0" || s.Commit != want.Commit || s.Dirty == nil || *s.Dirty != want.Dirty {
			t.Errorf("%s snapshot identity = %s/%s/%d/%s/%s/%v, want %s/%s/%d/v0.4.0/%s/%v", name, s.HostID, s.InstanceID, s.APIRevision, s.AtelierVersion, s.Commit, s.Dirty, want.HostID, want.InstanceID, want.APIRevision, want.Commit, want.Dirty)
		}
		if !slices.Contains(s.Capabilities, "server") || !slices.Contains(s.Capabilities, "job") {
			t.Errorf("%s capabilities = %v", name, s.Capabilities)
		}
		if s.HostStatus == nil || s.HostStatus.Hostname != name || s.HostStatus.HostID != want.HostID {
			t.Errorf("%s host_status = %+v", name, s.HostStatus)
		}
		if s.Endpoint != "unix://"+ts.Socket || s.DNSName != name+".example.ts.net" || s.LastSeen == nil || s.LastError != "" {
			t.Errorf("%s snapshot = %+v", name, s)
		}
	}

	// host.list is sorted, with this machine among its peers, and
	// filters by host.
	h.waitPeer("mac", online)
	if hosts := hostsOf(h.status()); !slices.Equal(hosts, []string{"mac", "vm1", "ws1"}) {
		t.Errorf("host.list hosts = %v, want [mac vm1 ws1]", hosts)
	}
	raw, err := h.call("host.list", fleet.ListParams{IncludeStatus: true, StatusParams: fleet.StatusParams{Hosts: []string{"ws1"}}})
	if err != nil {
		t.Fatal(err)
	}
	var one fleet.Inventory
	if err := json.Unmarshal(raw, &one); err != nil || len(one.Hosts) != 1 || one.Hosts[0].Host != "ws1" {
		t.Errorf("host.list {host: ws1} = %s, %v", raw, err)
	}
	if !bytes.Contains(raw, []byte(`"commit":"`+ws1Commit+`"`)) || !bytes.Contains(raw, []byte(`"dirty":false`)) {
		t.Errorf("host.list {host: ws1} JSON should carry commit and explicit dirty:false, got %s", raw)
	}
	vmRaw, err := h.call("host.list", fleet.ListParams{IncludeStatus: true, StatusParams: fleet.StatusParams{Hosts: []string{"vm1"}}})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(vmRaw, []byte(`"commit":"`+vm1Commit+`"`)) || !bytes.Contains(vmRaw, []byte(`"dirty":true`)) {
		t.Errorf("host.list {host: vm1} JSON should carry commit and explicit dirty:true, got %s", vmRaw)
	}
	if _, err := h.call("host.list", fleet.ListParams{IncludeStatus: true, StatusParams: fleet.StatusParams{Hosts: []string{"nope"}}}); err != nil {
		t.Errorf("host.list {host: nope} = %v, want an unknown row", err)
	}

	raw, err = h.call("host.list", struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	var list fleet.Inventory
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Hosts) != 3 || list.Hosts[0].Host != "mac" || !list.Hosts[0].Self || list.Hosts[1].Host != "vm1" || list.Hosts[1].Self ||
		list.Hosts[1].Status != fleet.Online || list.Hosts[2].InstanceID != serverStatus(t, ws1).InstanceID {
		t.Errorf("host.list = %s", raw)
	}

	// This machine and the peers were announced as they were found, then
	// the peers as they came online.
	added := []string{}
	for len(added) < 3 {
		s := snapshotOf(t, h.waitEvent(fleet.TopicAdded, func(json.RawMessage) bool { return true }))
		added = append(added, s.Host)
	}
	if slices.Sort(added); !slices.Equal(added, []string{"mac", "vm1", "ws1"}) {
		t.Errorf("host.list.added for %v", added)
	}
	h.waitEvent(fleet.TopicUpdated, func(d json.RawMessage) bool { return online(snapshotOf(t, d)) })
}

func TestEventPropagation(t *testing.T) {
	ws1 := testserver.StartWith(t, testserver.Options{Hostname: "ws1"})
	h := newHarness(t, peerOf("ws1", ws1))
	h.waitPeer("ws1", online)

	// A job's log lines aren't followed; its progress is.
	if err := ws1.Publish("job.log", map[string]string{"job_id": "job_1", "kind": "log", "line": "hello"}); err != nil {
		t.Fatal(err)
	}
	if err := ws1.Publish("job.event", map[string]string{"job_id": "job_1", "kind": "progress", "phase": "staging"}); err != nil {
		t.Fatal(err)
	}
	data := h.waitEvent(fleet.TopicUpdated, func(d json.RawMessage) bool {
		s := snapshotOf(t, d)
		return s.LastEvent != nil && s.LastEvent.Topic == "job.event"
	})
	s := snapshotOf(t, data)
	if s.Host != "ws1" || !bytes.Contains(s.LastEvent.Data, []byte(`"phase":"staging"`)) {
		t.Errorf("the first host.list.updated for a job.event = %s, want its progress", data)
	}
	got := h.waitPeer("ws1", func(s fleet.Snapshot) bool { return s.LastEvent != nil && s.LastEvent.Topic == "job.event" })
	if !bytes.Contains(got.LastEvent.Data, []byte("staging")) {
		t.Errorf("cached last_event = %+v", got.LastEvent)
	}

	// The peer's host.list.* events aren't followed, so fleets that follow each
	// other can't echo each other's events.
	if err := ws1.Publish("host.list.updated", map[string]string{"host": "loop"}); err != nil {
		t.Fatal(err)
	}
	if err := ws1.Publish("host.changed", map[string]string{"why": "test"}); err != nil {
		t.Fatal(err)
	}
	data = h.waitEvent(fleet.TopicUpdated, func(d json.RawMessage) bool {
		s := snapshotOf(t, d)
		return s.LastEvent != nil && s.LastEvent.Topic != "job.event"
	})
	if s := snapshotOf(t, data); s.LastEvent.Topic != "host.changed" {
		t.Errorf("the event after job.event was %s, want host.changed", s.LastEvent.Topic)
	}
}

func TestReconnect(t *testing.T) {
	ws1 := testserver.StartWith(t, testserver.Options{Hostname: "ws1"})
	h := newHarness(t, peerOf("ws1", ws1))
	before := h.waitPeer("ws1", online)

	ws1.Stop(t)
	gone := h.waitPeer("ws1", func(s fleet.Snapshot) bool { return s.Status == fleet.Unreachable })
	if gone.LastError == "" || gone.InstanceID != before.InstanceID {
		t.Errorf("unreachable snapshot = %+v", gone)
	}
	if _, err := h.call("host.call", fleet.CallParams{Hosts: []string{"ws1"}, Method: "server.ping"}); codeOf(t, err) != rpc.CodeUnavailable {
		t.Errorf("host.call to an unreachable peer = %v, want unavailable", err)
	}

	// The same machine comes back as a new instance.
	again := testserver.StartWith(t, testserver.Options{Dir: ws1.Dir, Hostname: "ws1"})
	want := serverStatus(t, again)
	if want.InstanceID == before.InstanceID || want.HostID != before.HostID {
		t.Fatalf("restarted ws1 is %s/%s, was %s/%s", want.HostID, want.InstanceID, before.HostID, before.InstanceID)
	}
	data := h.waitEvent(fleet.TopicRestarted, func(json.RawMessage) bool { return true })
	var restarted fleet.Restarted
	if err := json.Unmarshal(data, &restarted); err != nil {
		t.Fatal(err)
	}
	if restarted != (fleet.Restarted{Host: "ws1", PreviousInstanceID: before.InstanceID, InstanceID: want.InstanceID}) {
		t.Errorf("host.list.restarted = %+v", restarted)
	}
	back := h.waitPeer("ws1", online)
	if back.InstanceID != want.InstanceID || back.LastError != "" {
		t.Errorf("recovered snapshot = %+v", back)
	}
}

// freezer is a Unix socket proxy to a server whose event streams can go
// silent, as over a connection that died without closing: it stops
// forwarding GET /ws connections, and only those.
type freezer struct {
	path   string
	frozen chan struct{}
	once   sync.Once
}

func newFreezer(t *testing.T, upstream string) *freezer {
	t.Helper()
	fz := &freezer{path: filepath.Join(testutil.SocketDir(t), "proxy.sock"), frozen: make(chan struct{})}
	ln, err := net.Listen("unix", fz.path)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	track := func(c net.Conn) {
		mu.Lock()
		defer mu.Unlock()
		conns = append(conns, c)
	}
	t.Cleanup(func() {
		ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			c.Close()
		}
	})
	// pipe copies from src to dst, dropping what it reads once the freezer
	// froze, if the connection is a WebSocket's. Only the client's side
	// tells, in its first request.
	pipe := func(dst, src net.Conn, ws *atomic.Bool, client bool) {
		buf := make([]byte, 32<<10)
		for first := true; ; first = false {
			n, err := src.Read(buf)
			if err != nil {
				return
			}
			if client && first && bytes.Contains(bytes.ToLower(buf[:n]), []byte("upgrade: websocket")) {
				ws.Store(true)
			}
			select {
			case <-fz.frozen:
				if ws.Load() {
					continue
				}
			default:
			}
			if _, err := dst.Write(buf[:n]); err != nil {
				return
			}
		}
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			track(c)
			up, err := net.Dial("unix", upstream)
			if err != nil {
				c.Close()
				continue
			}
			track(up)
			ws := new(atomic.Bool)
			go pipe(up, c, ws, true)
			go pipe(c, up, ws, false)
		}
	}()
	return fz
}

func (fz *freezer) freeze() { fz.once.Do(func() { close(fz.frozen) }) }

// TestSilentEventStream checks a peer whose event stream goes silent,
// though it still answers calls, is noticed within a call timeout, and
// doesn't hold up shutdown.
func TestSilentEventStream(t *testing.T) {
	ws1 := testserver.StartWith(t, testserver.Options{Hostname: "ws1"})
	fz := newFreezer(t, ws1.Socket)
	const callTimeout = 300 * time.Millisecond
	h := newHarnessWith(t, fleet.Timings{
		Interval:    time.Hour,
		Heartbeat:   50 * time.Millisecond,
		CallTimeout: callTimeout,
		MinBackoff:  time.Hour,
		MaxBackoff:  time.Hour,
	}, fleet.Peer{Host: "ws1", Target: "unix://" + fz.path})
	h.waitPeer("ws1", online)

	fz.freeze()
	start := time.Now()
	gone := h.waitPeer("ws1", func(s fleet.Snapshot) bool { return s.Status == fleet.Unreachable })
	// A heartbeat, a call timeout, and no closing handshake to wait out.
	if took := time.Since(start); took > callTimeout+2*time.Second {
		t.Errorf("noticing a silent event stream took %s; last_error %q", took, gone.LastError)
	}

	start = time.Now()
	h.mac.Stop(t)
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("shutting down beside a silent peer took %s", took)
	}
}

func TestDiscovery(t *testing.T) {
	ws1 := testserver.StartWith(t, testserver.Options{Hostname: "ws1"})
	vm1 := testserver.StartWith(t, testserver.Options{Hostname: "vm1"})
	h := newHarness(t, peerOf("ws1", ws1), peerOf("vm1", vm1))
	h.waitPeer("vm1", online)

	h.src.set(nil, peerOf("ws1", ws1))
	data := h.waitEvent(fleet.TopicRemoved, func(json.RawMessage) bool { return true })
	if s := snapshotOf(t, data); s.Host != "vm1" {
		t.Errorf("host.list.removed = %s", data)
	}
	if hosts := hostsOf(h.status()); !slices.Equal(hosts, []string{"mac", "ws1"}) {
		t.Errorf("host.list after vm1 left = %v", hosts)
	}

	// Discovery failing keeps the peers already known, and this machine.
	h.src.set(errors.New("tailscale is away"))
	time.Sleep(60 * time.Millisecond)
	if hosts := hostsOf(h.status()); !slices.Equal(hosts, []string{"mac", "ws1"}) {
		t.Errorf("host.list while discovery fails = %v", hosts)
	}

	// Discovery never makes this machine its own peer: an entry marked
	// Self names it, and isn't followed.
	h.src.set(nil, peerOf("ws1", ws1), fleet.Peer{Host: "mac", Target: "unix://" + h.mac.Socket, Self: true})
	time.Sleep(60 * time.Millisecond)
	if snaps := h.status(); !slices.Equal(hostsOf(snaps), []string{"mac", "ws1"}) || !snaps[0].Self || snaps[0].Endpoint != "local" {
		t.Errorf("host.list with this machine discovered = %+v", snaps)
	}
}

func TestNotSupportedUntilDiscovered(t *testing.T) {
	fleet.SetTimings(t, fleet.Timings{Interval: time.Hour})
	mac := testserver.Start(t)
	fleet.Register(mac.Server, fleet.Config{
		Source: func(context.Context) ([]fleet.Peer, error) { return nil, errors.New("no tailscale") },
	})
	// Use an admitted local caller so host.call reaches the capability check.
	c := testclient.New(t, mac)
	for _, m := range []string{"host.list", "host.call"} {
		params := ""
		if m == "host.call" {
			params = `{"hosts":["ws1"],"method":"server.ping"}`
		}
		_, err := testclient.Call(t, c, m, params)
		if err == nil || err.Data.Code != rpc.CodeNotSupported {
			t.Errorf("%s without discovery = %v, want not_supported", m, err)
		}
	}
}

func TestReady(t *testing.T) {
	h := newHarness(t)
	h.waitEvent(fleet.TopicReady, func(json.RawMessage) bool { return true })
	// host.list.* is live by the time host.list.ready is sent, with no peers, and
	// this machine once it's read.
	if snaps := h.status(); len(snaps) > 1 || len(snaps) == 1 && !snaps[0].Self {
		t.Errorf("host.list = %+v, want at most this machine", snaps)
	}
	h.waitPeer("mac", online)

	// Only the first discovery publishes it.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	for {
		ev, err := h.events.Next(ctx)
		if err != nil {
			break
		}
		if ev.Topic == fleet.TopicReady {
			t.Fatal("host.list.ready was published again")
		}
	}
}

func TestCallRejectsAmbiguousParamsBeforeForwarding(t *testing.T) {
	ws1 := testserver.StartWith(t, testserver.Options{Hostname: "ws1"})
	var calls atomic.Int32
	rpc.Register(ws1.Registry(), rpc.Spec{Name: "test.save", Summary: "Save.", Safety: rpc.Mutating},
		func(_ context.Context, p struct {
			Value string `json:"value,omitempty"`
		}) (bool, error) {
			calls.Add(1)
			return true, nil
		})
	h := newHarness(t, peerOf("ws1", ws1))
	h.waitPeer("ws1", online)

	_, err := h.call("host.call", json.RawMessage(`{"hosts":["ws1"],"method":"test.save","params":{"value":"x","v\u0061lue":"y"}}`))
	var e *rpc.Error
	if !errors.As(err, &e) || e.Data.Code != rpc.CodeBadRequest || e.Data.Field != "params.value" {
		t.Errorf("host.call = %v, want bad_request at params.value on the forwarding server", err)
	}
	// The peer owns the method's schema, so it checks typed nulls.
	_, err = h.call("host.call", json.RawMessage(`{"hosts":["ws1"],"method":"test.save","params":{"value":null}}`))
	if !errors.As(err, &e) || e.Data.Code != rpc.CodeBadRequest || e.Data.Field != "value" || !strings.Contains(e.Message, "not null") {
		t.Errorf("host.call = %v, want bad_request at value from the peer", err)
	}
	if calls.Load() != 0 {
		t.Error("ambiguous params reached the peer's handler")
	}
}

func TestCall(t *testing.T) {
	ws1 := testserver.StartWith(t, testserver.Options{Hostname: "ws1"})
	h := newHarness(t, peerOf("ws1", ws1))
	h.waitPeer("ws1", online)

	raw, err := h.call("host.call", fleet.CallParams{Hosts: []string{"ws1"}, Method: "host.status"})
	if err != nil {
		t.Fatal(err)
	}
	var hs struct {
		Hostname string `json:"hostname"`
		HostID   string `json:"host_id"`
	}
	if err := json.Unmarshal(raw, &hs); err != nil || hs.Hostname != "ws1" || hs.HostID != serverStatus(t, ws1).HostID {
		t.Errorf("host.call host.status = %s, %v", raw, err)
	}
	raw, err = h.call("host.call", fleet.CallParams{Hosts: []string{"ws1"}, Method: "help.method", Params: json.RawMessage(`{"method":"server.ping"}`)})
	if err != nil || !bytes.Contains(raw, []byte(`"name":"server.ping"`)) {
		t.Errorf("host.call help.method = %s, %v", raw, err)
	}

	// The peer's errors come back unchanged.
	for name, tt := range map[string]struct {
		params fleet.CallParams
		want   rpc.Error
	}{
		"unknown method": {fleet.CallParams{Hosts: []string{"ws1"}, Method: "nope.nope"}, rpc.Error{Code: -32601, Message: "unknown method \"nope.nope\"; see `atelier api list`", Data: rpc.ErrorData{Code: rpc.CodeNotFound}}},
		"bad params":     {fleet.CallParams{Hosts: []string{"ws1"}, Method: "server.ping", Params: json.RawMessage(`{"x":1}`)}, rpc.Error{Code: -32602, Message: "unknown field \"x\"; see `atelier api describe server.ping`", Data: rpc.ErrorData{Code: rpc.CodeBadRequest, Field: "x"}}},
		"not supported":  {fleet.CallParams{Hosts: []string{"ws1"}, Method: "events.subscribe", Params: json.RawMessage(`{"topics":["*"]}`)}, rpc.Error{Code: -32005, Message: "events.subscribe only works over GET /ws", Data: rpc.ErrorData{Code: rpc.CodeNotSupported}}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := h.call("host.call", tt.params)
			var e *rpc.Error
			if !errors.As(err, &e) || *e != tt.want {
				t.Errorf("host.call = %#v, want %#v", err, tt.want)
			}
		})
	}

	// And host.call's own.
	for name, tt := range map[string]struct {
		params fleet.CallParams
		code   rpc.ErrorCode
	}{
		"unknown host": {fleet.CallParams{Hosts: []string{"nope"}, Method: "server.ping"}, rpc.CodeNotFound},
		"no host":      {fleet.CallParams{Method: "server.ping"}, rpc.CodeBadRequest},
		"no method":    {fleet.CallParams{Hosts: []string{"ws1"}}, rpc.CodeBadRequest},
		"recursion":    {fleet.CallParams{Hosts: []string{"ws1"}, Method: "host.call"}, rpc.CodeRefused},
		"array params": {fleet.CallParams{Hosts: []string{"ws1"}, Method: "server.ping", Params: json.RawMessage(`[1]`)}, rpc.CodeBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := h.call("host.call", tt.params); codeOf(t, err) != tt.code {
				t.Errorf("host.call = %v, want %s", err, tt.code)
			}
		})
	}

}

// TestCallRefusedOverTailnet checks host.call can't be relayed through the
// tailnet listener, though the read-only methods can be read there.
func TestCallRefusedOverTailnet(t *testing.T) {
	ws1 := testserver.StartWith(t, testserver.Options{Hostname: "ws1"})
	h := newHarness(t, peerOf("ws1", ws1))
	h.waitPeer("ws1", online)

	target, err := client.Resolve(context.Background(), h.mac.Tailnet)
	if err != nil {
		t.Fatal(err)
	}
	c := client.New(target)
	defer c.Close()
	raw, err := c.Call(context.Background(), "help.method", json.RawMessage(`{"method":"host.call"}`))
	if err != nil {
		t.Fatal(err)
	}
	var doc rpc.MethodDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Available || doc.Access != "local_only" || doc.UnavailableReason != "local_only" {
		t.Errorf("peer discovery of host.call = %+v", doc)
	}
	_, err = c.Call(context.Background(), "host.call", json.RawMessage(`{"hosts":["ws1"],"method":"server.ping"}`))
	if code := codeOf(t, err); code != rpc.CodeRefused {
		t.Errorf("host.call over the tailnet listener = %v, want refused", err)
	}
	if result, err := c.Call(context.Background(), "host.list", json.RawMessage(`{"include_status":true}`)); err != nil || !bytes.Contains(result, []byte(`"host":"ws1"`)) {
		t.Errorf("host.list over the tailnet listener = %s, %v", result, err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws://"+h.mac.Tailnet+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	call := func(method string, params json.RawMessage) rpc.Response {
		t.Helper()
		if err := wsjson.Write(ctx, conn, rpc.Request{JSONRPC: "2.0", ID: json.RawMessage("1"), Method: method, Params: params}); err != nil {
			t.Fatal(err)
		}
		var resp rpc.Response
		if err := wsjson.Read(ctx, conn, &resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}
	if r := call("help.method", json.RawMessage(`{"method":"host.call"}`)); !bytes.Equal(r.Result, raw) {
		t.Errorf("peer WebSocket discovery differs from POST: %s %v", r.Result, r.Error)
	}
	if r := call("host.call", json.RawMessage(`{"hosts":["ws1"],"method":"server.ping"}`)); r.Error == nil || r.Error.Data.Code != rpc.CodeRefused {
		t.Errorf("peer WebSocket relay = %s %v, want refused", r.Result, r.Error)
	}
}

// TestStatusLatency checks host.list answers from memory: its median
// in-process call takes well under a millisecond.
func TestStatusLatency(t *testing.T) {
	ws1 := testserver.StartWith(t, testserver.Options{Hostname: "ws1"})
	vm1 := testserver.StartWith(t, testserver.Options{Hostname: "vm1"})
	h := newHarness(t, peerOf("ws1", ws1), peerOf("vm1", vm1))
	h.waitPeer("ws1", online)
	h.waitPeer("vm1", online)

	reg := h.mac.Registry()
	const n = 201
	times := make([]time.Duration, n)
	for i := range times {
		start := time.Now()
		raw, err := reg.Call(context.Background(), "host.list", json.RawMessage(`{"include_status":true}`))
		times[i] = time.Since(start)
		if err != nil || !bytes.Contains(raw, []byte(`"host":"vm1"`)) {
			t.Fatalf("host.list = %s, %v", raw, err)
		}
	}
	sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
	if median := times[n/2]; median >= time.Millisecond {
		t.Errorf("host.list median = %s, want under 1ms", median)
	}
}

// TestCapabilitiesRefresh checks a peer's capabilities are refreshed by the
// heartbeat, and the change published.
func TestCapabilitiesRefresh(t *testing.T) {
	ws1 := testserver.StartWith(t, testserver.Options{Hostname: "ws1"})
	var live atomic.Bool
	ws1.AddCapability("flip", func(context.Context) bool { return live.Load() })
	h := newHarness(t, peerOf("ws1", ws1))
	if s := h.waitPeer("ws1", online); slices.Contains(s.Capabilities, "flip") {
		t.Fatalf("capabilities before the flip = %v", s.Capabilities)
	}
	live.Store(true)
	h.waitEvent(fleet.TopicUpdated, func(d json.RawMessage) bool {
		return slices.Contains(snapshotOf(t, d).Capabilities, "flip")
	})
	h.waitPeer("ws1", func(s fleet.Snapshot) bool { return slices.Contains(s.Capabilities, "flip") })
}

// TestBuildInfoRefresh checks a peer's commit and dirty state are propagated
// on hydration and refreshed on heartbeat, publishing host.list.updated when
// either changes independently and preserving explicit dirty:false in JSON.
func TestBuildInfoRefresh(t *testing.T) {
	const (
		commitA = "1111111111111111111111111111111111111111"
		commitB = "2222222222222222222222222222222222222222"
	)
	var current atomic.Pointer[version.Info]
	current.Store(&version.Info{Version: "v0.4.0", Commit: commitA, Dirty: false})
	ws1 := testserver.StartWith(t, testserver.Options{
		Hostname: "ws1",
		Build:    func() version.Info { return *current.Load() },
	})
	h := newHarness(t, peerOf("ws1", ws1))
	if s := h.waitPeer("ws1", online); s.Commit != commitA || s.Dirty == nil || *s.Dirty {
		t.Fatalf("hydrated snapshot = %q/%v, want %q/false", s.Commit, s.Dirty, commitA)
	}

	// 1. Flipping dirty alone triggers a heartbeat update with dirty:true.
	current.Store(&version.Info{Version: "v0.4.0", Commit: commitA, Dirty: true})
	ev := h.waitEvent(fleet.TopicUpdated, func(d json.RawMessage) bool {
		s := snapshotOf(t, d)
		return s.Host == "ws1" && s.Commit == commitA && s.Dirty != nil && *s.Dirty
	})
	if !bytes.Contains(ev, []byte(`"dirty":true`)) {
		t.Errorf("dirty-flip event JSON = %s, want dirty:true", ev)
	}
	if s := h.waitPeer("ws1", func(s fleet.Snapshot) bool { return s.Dirty != nil && *s.Dirty }); s.Commit != commitA {
		t.Errorf("after dirty flip: snapshot = %+v", s)
	}

	// 2. Changing commit alone (while keeping dirty:true) triggers a heartbeat update.
	current.Store(&version.Info{Version: "v0.4.0", Commit: commitB, Dirty: true})
	ev = h.waitEvent(fleet.TopicUpdated, func(d json.RawMessage) bool {
		s := snapshotOf(t, d)
		return s.Host == "ws1" && s.Commit == commitB && s.Dirty != nil && *s.Dirty
	})
	if !bytes.Contains(ev, []byte(`"commit":"`+commitB+`"`)) || !bytes.Contains(ev, []byte(`"dirty":true`)) {
		t.Errorf("commit-only event JSON = %s, want commitB and dirty:true", ev)
	}
	if s := h.waitPeer("ws1", func(s fleet.Snapshot) bool { return s.Commit == commitB }); s.Dirty == nil || !*s.Dirty {
		t.Errorf("after commit-only change: snapshot = %+v", s)
	}

	// 3. Clearing dirty alone triggers a heartbeat update with explicit dirty:false.
	current.Store(&version.Info{Version: "v0.4.0", Commit: commitB, Dirty: false})
	ev = h.waitEvent(fleet.TopicUpdated, func(d json.RawMessage) bool {
		s := snapshotOf(t, d)
		return s.Host == "ws1" && s.Commit == commitB && s.Dirty != nil && !*s.Dirty
	})
	if !bytes.Contains(ev, []byte(`"dirty":false`)) {
		t.Errorf("dirty-clear event JSON = %s, want explicit dirty:false", ev)
	}
	if s := h.waitPeer("ws1", func(s fleet.Snapshot) bool { return s.Commit == commitB && s.Dirty != nil && !*s.Dirty }); s.Commit != commitB {
		t.Errorf("after dirty clear: snapshot = %+v", s)
	}
}

// TestPeerReadLimit checks a peer's oversized answer is refused rather than
// read whole.
func TestPeerReadLimit(t *testing.T) {
	ws1 := testserver.StartWith(t, testserver.Options{Hostname: "ws1"})
	rpc.Register(ws1.Registry(), rpc.Spec{
		Name: "test.big", Summary: "Answer with 2 MiB.", Safety: rpc.ReadOnly,
		Examples: []rpc.Example{{Title: "Call it", Params: struct{}{}}},
	}, func(context.Context, struct{}) (string, error) { return strings.Repeat("x", 2<<20), nil })
	h := newHarness(t, peerOf("ws1", ws1))
	h.waitPeer("ws1", online)
	_, err := h.call("host.call", fleet.CallParams{Hosts: []string{"ws1"}, Method: "test.big"})
	if codeOf(t, err) != rpc.CodeUnavailable || !strings.Contains(err.Error(), "more than") {
		t.Errorf("host.call for 2 MiB = %v, want unavailable for its size", err)
	}
}

// TestChattyPeerJob checks a peer's job that logs lines as fast as it can
// doesn't knock the peer offline: its log lines aren't followed.
func TestChattyPeerJob(t *testing.T) {
	ws1 := testserver.StartWith(t, testserver.Options{Hostname: "ws1"})
	h := newHarness(t, peerOf("ws1", ws1))
	h.waitPeer("ws1", online)
	snap, err := ws1.Jobs().Start("test.chatty", func(ctx context.Context, o *job.Job) (any, error) {
		return nil, o.Exec(ctx, "seq", "1", "600")
	})
	if err != nil {
		t.Fatal(err)
	}
	h.waitEvent(fleet.TopicUpdated, func(d json.RawMessage) bool {
		s := snapshotOf(t, d)
		if s.Status != fleet.Online {
			t.Fatalf("ws1 went %s during a chatty job: %s", s.Status, s.LastError)
		}
		if s.LastEvent != nil && s.LastEvent.Topic == job.LogTopic {
			t.Fatalf("followed a log line: %s", s.LastEvent.Data)
		}
		return s.LastEvent != nil && bytes.Contains(s.LastEvent.Data, []byte(`"job_id":"`+snap.JobID+`","kind":"done"`))
	})
}

// TestCallReachesProvider checks host.call reaches a method a local client
// provides on the peer, such as Atelier.app's mac.*.
func TestCallReachesProvider(t *testing.T) {
	ws1 := testserver.StartWith(t, testserver.Options{Hostname: "ws1", Tailscale: tailnet, WhoIs: fromWS1})
	h := newHarness(t, fleet.Peer{Host: "ws1", Target: "http://" + ws1.Tailnet})
	h.waitPeer("ws1", online)

	// The provider, on ws1's server.sock.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	local := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "unix", ws1.Socket)
	}}}
	defer local.CloseIdleConnections()
	conn, _, err := websocket.Dial(ctx, "ws://atelier/ws", &websocket.DialOptions{HTTPClient: local})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	read := func() map[string]json.RawMessage {
		t.Helper()
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	write := func(msg string) {
		t.Helper()
		if err := conn.Write(ctx, websocket.MessageText, []byte(msg)); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"jsonrpc":"2.0","id":1,"method":"provider.register","params":` + mac.Registration + `}`)
	if m := read(); m["error"] != nil {
		t.Fatalf("provider.register = %s", m["error"])
	}
	for _, method := range []string{"mac.config.init", "mac.config.reload"} {
		doc, err := h.call("host.call", fleet.CallParams{Hosts: []string{"ws1"}, Method: "help.method", Params: json.RawMessage(`{"method":"` + method + `"}`)})
		var live rpc.MethodDoc
		if err != nil || json.Unmarshal(doc, &live) != nil || live.Available || live.UnavailableReason != "local_only" {
			t.Fatalf("relay discovery: %s %v", doc, err)
		}
		if _, err := h.call("host.call", fleet.CallParams{Hosts: []string{"ws1"}, Method: method}); err == nil || rpc.AsError(err).Data.Code != rpc.CodeRefused {
			t.Fatalf("%s via host.call: %v", method, err)
		}
	}
	// The next forwarded call must be mac.notify, never a denied write.
	type answer struct {
		raw json.RawMessage
		err error
	}
	done := make(chan answer, 1)
	go func() {
		raw, err := h.call("host.call", fleet.CallParams{Hosts: []string{"ws1"}, Method: "mac.notify", Params: json.RawMessage(`{"title":"build done"}`)})
		done <- answer{raw, err}
	}()
	req := read()
	if string(req["method"]) != `"mac.notify"` || string(req["params"]) != `{"title":"build done"}` {
		t.Errorf("forwarded %v", req)
	}
	write(`{"jsonrpc":"2.0","id":` + string(req["id"]) + `,"result":{"delivered":true}}`)
	if a := <-done; a.err != nil || string(a.raw) != `{"delivered":true}` {
		t.Errorf("host.call mac.notify = %s, %v", a.raw, a.err)
	}
}

// TestSelf checks this machine is a member of the fleet with no peers: it's
// published as host.list.added after host.list.ready, and listed and
// snapshotted, flagged self, always online, at endpoint local.
func TestSelf(t *testing.T) {
	h := newHarness(t)
	// The first fleet events are host.list.ready, then this machine.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var first []rpc.Event
	for len(first) < 2 {
		ev, err := h.events.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		first = append(first, ev)
	}
	if first[0].Topic != fleet.TopicReady || first[1].Topic != fleet.TopicAdded {
		t.Fatalf("first fleet events = %s, %s; want host.list.ready, host.list.added", first[0].Topic, first[1].Topic)
	}
	want := serverStatus(t, h.mac)
	h.waitPeer("mac", online)
	if s := snapshotOf(t, first[1].Data); s.Host != "mac" || !s.Self || s.Status != fleet.Connecting {
		t.Errorf("host.list.added = %s", first[1].Data)
	}
	if !bytes.Contains(first[1].Data, []byte(`"self":true`)) {
		t.Errorf("host.list.added JSON = %s, want self:true", first[1].Data)
	}

	raw, err := h.call("host.list", struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	var list fleet.Inventory
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Hosts) != 1 {
		t.Fatalf("host.list = %s, want this machine", raw)
	}
	if e := list.Hosts[0]; e.Host != "mac" || !e.Self || e.Endpoint != "local" || e.Status != fleet.Online ||
		e.DNSName != "mac.example.ts.net" || e.InstanceID != want.InstanceID || e.LastSeen == nil || e.LastError != "" {
		t.Errorf("host.list = %s", raw)
	}

	// Asked for by name, as any other member.
	raw, err = h.call("host.list", fleet.ListParams{IncludeStatus: true, StatusParams: fleet.StatusParams{Hosts: []string{"mac"}}})
	if err != nil {
		t.Fatal(err)
	}
	var st fleet.Inventory
	if err := json.Unmarshal(raw, &st); err != nil || len(st.Hosts) != 1 {
		t.Fatalf("host.list {host: mac} = %s, %v", raw, err)
	}
	s := st.Hosts[0]
	// It's read once host.list.* is live, so its capabilities list fleet.
	if !s.Self || s.HostID != want.HostID || s.APIRevision != want.APIRevision || s.AtelierVersion != want.AtelierVersion ||
		s.Commit != want.Commit || s.HostStatus == nil || s.HostStatus.Hostname != "mac" || !slices.Contains(s.Capabilities, "fleet") {
		t.Errorf("host.list {host: mac} = %s", raw)
	}
}

// TestSelfRenamed follows this machine's name as Tailscale comes up after
// its server: named after its hostname at first, it takes its MagicDNS
// name, which peers know it by, and is announced as removed under the old
// name and added under the new one. A read without a MagicDNS name, as
// while Tailscale is briefly unreadable, keeps it.
func TestSelfRenamed(t *testing.T) {
	var up atomic.Bool
	probe := func(ctx context.Context) (tailscale.Status, error) {
		if !up.Load() {
			return tailscale.Status{BackendState: "Starting"}, nil
		}
		st, err := tailnet(ctx)
		st.Self.DNSName = "mini.example.ts.net."
		return st, err
	}
	h := newHarnessFor(t, fast, testserver.Options{Hostname: "Jeremys-Mac-mini", Tailscale: probe}, nil)
	if s := h.waitPeer("Jeremys-Mac-mini", online); !s.Self || s.DNSName != "" {
		t.Errorf("this machine before Tailscale = %+v", s)
	}

	up.Store(true)
	gone := snapshotOf(t, h.waitEvent(fleet.TopicRemoved, func(json.RawMessage) bool { return true }))
	came := snapshotOf(t, h.waitEvent(fleet.TopicAdded, func(d json.RawMessage) bool { return snapshotOf(t, d).Self }))
	if gone.Host != "Jeremys-Mac-mini" || !gone.Self {
		t.Errorf("host.list.removed = %+v", gone)
	}
	if came.Host != "mini" || came.DNSName != "mini.example.ts.net" || came.HostStatus == nil || came.HostStatus.Tailscale.DNSName != "mini.example.ts.net" {
		t.Errorf("host.list.added = %+v", came)
	}
	if hosts := hostsOf(h.status()); !slices.Equal(hosts, []string{"mini"}) {
		t.Errorf("host.list hosts = %v, want [mini]", hosts)
	}
	if _, err := h.call("host.list", fleet.ListParams{IncludeStatus: true, StatusParams: fleet.StatusParams{Hosts: []string{"mini"}}}); err != nil {
		t.Errorf("host.list {host: mini} = %v", err)
	}
	if _, err := h.call("host.list", fleet.ListParams{IncludeStatus: true, StatusParams: fleet.StatusParams{Hosts: []string{"Jeremys-Mac-mini"}}}); err != nil {
		t.Errorf("host.list under the old name = %v, want an unknown row", err)
	}
	if _, err := h.call("host.call", fleet.CallParams{Hosts: []string{"mini"}, Method: "server.ping"}); err != nil {
		t.Errorf("host.call mini = %v", err)
	}

	up.Store(false)
	if err := h.mac.Publish("host.changed", map[string]string{"why": "tailscale"}); err != nil {
		t.Fatal(err)
	}
	s := snapshotOf(t, h.waitEvent(fleet.TopicUpdated, func(d json.RawMessage) bool {
		s := snapshotOf(t, d)
		return s.LastEvent != nil && s.LastEvent.Topic == "host.changed"
	}))
	if s.Host != "mini" || s.DNSName != "mini.example.ts.net" || s.HostStatus.Tailscale.State != "starting" {
		t.Errorf("this machine with Tailscale unreadable = %+v", s)
	}
}

// TestSelfNeverShadowsPeer checks a name this machine took from its
// hostname alone never hides a peer the Source lists by that name: the
// peer stays listed, and host.call reaches it, until the Source names
// this machine, which is then listed under that name too.
func TestSelfNeverShadowsPeer(t *testing.T) {
	starting := func(context.Context) (tailscale.Status, error) {
		return tailscale.Status{BackendState: "Starting"}, nil
	}
	other := testserver.StartWith(t, testserver.Options{Hostname: "atelier"})
	peer := fleet.Peer{Host: "atelier", Target: "unix://" + other.Socket}
	h := newHarnessFor(t, fast, testserver.Options{Hostname: "atelier", Tailscale: starting}, nil, peer)
	callStatus := func(host string) server.Status {
		t.Helper()
		raw, err := h.call("host.call", fleet.CallParams{Hosts: []string{host}, Method: "server.status"})
		if err != nil {
			t.Fatalf("host.call %s = %v", host, err)
		}
		var st server.Status
		if err := json.Unmarshal(raw, &st); err != nil {
			t.Fatal(err)
		}
		return st
	}

	h.waitPeer("atelier", online)
	time.Sleep(100 * time.Millisecond) // this machine is read meanwhile
	if snaps := h.status(); len(snaps) != 2 || !snaps[0].Self || snaps[1].InstanceID != serverStatus(t, other).InstanceID {
		t.Errorf("host.list with this machine named as a peer = %+v", snaps)
	}
	if st := callStatus("atelier"); st.InstanceID != serverStatus(t, other).InstanceID {
		t.Errorf("host.call atelier reached %s, want the peer", st.InstanceID)
	}

	h.src.set(nil, peer, fleet.Peer{Host: "atelier-1", DNSName: "atelier-1.example.ts.net", Self: true})
	if s := snapshotOf(t, h.waitEvent(fleet.TopicAdded, func(d json.RawMessage) bool { return snapshotOf(t, d).Host == "atelier-1" })); s.Host != "atelier-1" || s.DNSName != "atelier-1.example.ts.net" {
		t.Errorf("this machine added as %+v", s)
	}
	if snaps := h.status(); !slices.Equal(hostsOf(snaps), []string{"atelier", "atelier-1"}) || snaps[0].Self || !snaps[1].Self {
		t.Errorf("host.list once the Source names this machine = %+v", snaps)
	}
	if st := callStatus("atelier"); st.InstanceID != serverStatus(t, other).InstanceID {
		t.Errorf("host.call atelier reached %s, want the peer", st.InstanceID)
	}
	if st := callStatus("atelier-1"); st.InstanceID != serverStatus(t, h.mac).InstanceID {
		t.Errorf("host.call atelier-1 reached %s, want this machine", st.InstanceID)
	}
}

// TestSelfNotWaitedFor checks a stalled read of this machine holds up
// neither host.list.ready nor the peers: this machine is listed while it is
// read, and announced once, after host.list.ready.
func TestSelfNotWaitedFor(t *testing.T) {
	release := make(chan struct{})
	ws1 := testserver.StartWith(t, testserver.Options{Hostname: "ws1"})
	h := newHarnessFor(t, fast, testserver.Options{Hostname: "mac", Tailscale: tailnet}, func(mac *testserver.Server) {
		mac.AddCapability("systemd", func(context.Context) bool { return true })
		rpc.Register(mac.Registry(), rpc.Spec{Name: "service.list", Summary: "Stalls.", Safety: rpc.ReadOnly, Capability: "systemd"},
			func(ctx context.Context, _ struct{}) (serviceapi.List, error) {
				select {
				case <-release:
					return fixtureServices, nil
				case <-ctx.Done():
					return serviceapi.List{}, ctx.Err()
				}
			})
	}, peerOf("ws1", ws1))

	start := time.Now()
	h.waitEvent(fleet.TopicReady, func(json.RawMessage) bool { return true })
	h.waitPeer("ws1", online)
	if took := time.Since(start); took > time.Second {
		t.Errorf("host.list.ready and ws1 took %s beside a stalled service.list", took)
	}
	if hosts := hostsOf(h.status()); !slices.Equal(hosts, []string{"mac", "ws1"}) {
		t.Errorf("host.list while this machine is read = %v, want [mac ws1]", hosts)
	}

	close(release)
	added := snapshotOf(t, h.waitEvent(fleet.TopicUpdated, func(d json.RawMessage) bool { return snapshotOf(t, d).Self && online(snapshotOf(t, d)) }))
	if added.Host != "mac" || len(added.Services) != 3 {
		t.Errorf("host.list.added for this machine = %+v", added)
	}
	// Once only.
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	for {
		ev, err := h.events.Next(ctx)
		if err != nil {
			break
		}
		if ev.Topic == fleet.TopicAdded && snapshotOf(t, ev.Data).Self {
			t.Fatal("this machine was added again")
		}
	}
}

// TestSelfFallsBehind checks this machine recovers from a watch of its
// server's events that fell behind, read again whole, and keeps its
// services when that read's service.list fails in a way that may pass.
func TestSelfFallsBehind(t *testing.T) {
	gate := make(chan struct{})
	var stalling atomic.Bool
	probe := func(ctx context.Context) (tailscale.Status, error) {
		if stalling.Load() {
			select {
			case <-gate:
			case <-ctx.Done():
			}
		}
		return tailnet(ctx)
	}
	var lists atomic.Int32
	h := newHarnessFor(t, fast, testserver.Options{Hostname: "mac", Tailscale: probe}, func(mac *testserver.Server) {
		mac.AddCapability("systemd", func(context.Context) bool { return true })
		rpc.Register(mac.Registry(), rpc.Spec{Name: "service.list", Summary: "Answers once.", Safety: rpc.ReadOnly, Capability: "systemd"},
			func(context.Context, struct{}) (serviceapi.List, error) {
				if lists.Add(1) == 1 {
					return fixtureServices, nil
				}
				return serviceapi.List{}, rpc.NewError(rpc.CodeUnavailable, "busy")
			})
	})
	h.waitPeer("mac", func(s fleet.Snapshot) bool { return len(s.Services) == 3 })

	// host.changed holds the fleet in host.status while more events than
	// the watch holds are published.
	stalling.Store(true)
	if err := h.mac.Publish("host.changed", map[string]string{"why": "test"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	for n := range 300 {
		if err := h.mac.Publish("rex.burst", map[string]int{"n": n}); err != nil {
			t.Fatal(err)
		}
	}
	stalling.Store(false)
	close(gate)

	// Read again whole, its services stay, though service.list failed.
	testutil.WaitFor(t, 10*time.Second, func() bool { return lists.Load() >= 2 })
	if s := h.waitPeer("mac", online); len(s.Services) != 3 || s.Services[2].Verdict == nil || s.Services[2].Verdict.Status != "needs_repair" {
		t.Errorf("this machine's services after falling behind = %+v", s.Services)
	}
	// And its events are followed again.
	repaired := serviceapi.VersionsOf(fixtureServices)
	repaired[2].Verdict = &serviceapi.Verdict{Status: "installed", Version: "0.1.15"}
	if err := h.mac.Publish(serviceapi.TopicVersions, serviceapi.VersionsEvent{Services: repaired}); err != nil {
		t.Fatal(err)
	}
	h.waitPeer("mac", func(s fleet.Snapshot) bool {
		return len(s.Services) == 3 && s.Services[2].Verdict != nil && s.Services[2].Verdict.Status == "installed"
	})
}

// TestSelfFollowsEvents keeps this machine's snapshot current from the
// events its own server publishes, each change published as
// host.list.updated, without following its host.list.* events.
func TestSelfFollowsEvents(t *testing.T) {
	ws1 := testserver.StartWith(t, testserver.Options{Hostname: "ws1"})
	var image atomic.Value
	image.Store("v0.2.1")
	h := newHarnessFor(t, fast, testserver.Options{
		Hostname: "mac", Tailscale: tailnet,
		OSImage: func() (string, bool) { return image.Load().(string), true },
	}, nil, peerOf("ws1", ws1))
	h.waitPeer("ws1", online)
	self := func(d json.RawMessage) bool { return snapshotOf(t, d).Self }

	// Its T3 service comes to need repair, then is repaired.
	needy := serviceapi.VersionsOf(fixtureServices)
	if err := h.mac.Publish(serviceapi.TopicVersions, serviceapi.VersionsEvent{Services: needy}); err != nil {
		t.Fatal(err)
	}
	s := snapshotOf(t, h.waitEvent(fleet.TopicUpdated, func(d json.RawMessage) bool { return self(d) && snapshotOf(t, d).Services != nil }))
	if s.Host != "mac" || len(s.Services) != 3 || s.Services[2].Verdict == nil || s.Services[2].Verdict.Status != "needs_repair" ||
		s.LastEvent == nil || s.LastEvent.Topic != serviceapi.TopicVersions {
		t.Errorf("host.list.updated for mac's service.versions = %+v", s)
	}
	repaired := serviceapi.VersionsOf(fixtureServices)
	repaired[2].Verdict = &serviceapi.Verdict{Status: "installed", Version: "0.1.15"}
	if err := h.mac.Publish(serviceapi.TopicVersions, serviceapi.VersionsEvent{Services: repaired}); err != nil {
		t.Fatal(err)
	}
	h.waitEvent(fleet.TopicUpdated, func(d json.RawMessage) bool {
		s := snapshotOf(t, d)
		return s.Self && len(s.Services) == 3 && s.Services[2].Verdict != nil && s.Services[2].Verdict.Status == "installed"
	})
	h.waitPeer("mac", func(s fleet.Snapshot) bool {
		return len(s.Services) == 3 && s.Services[2].Verdict != nil && s.Services[2].Verdict.Status == "installed"
	})

	// Its own host.list.* events aren't followed, so they can't loop; a host.*
	// event after one is the next it sees, with host.status read again.
	image.Store("v0.3.0")
	if err := h.mac.Publish("host.list.updated", map[string]string{"host": "loop"}); err != nil {
		t.Fatal(err)
	}
	if err := h.mac.Publish("host.changed", map[string]string{"why": "test"}); err != nil {
		t.Fatal(err)
	}
	s = snapshotOf(t, h.waitEvent(fleet.TopicUpdated, func(d json.RawMessage) bool {
		s := snapshotOf(t, d)
		return s.Self && s.LastEvent != nil && s.LastEvent.Topic != serviceapi.TopicVersions
	}))
	if s.LastEvent.Topic != "host.changed" || s.HostStatus == nil || s.HostStatus.OSImageVersion != "v0.3.0" {
		t.Errorf("the event after service.versions was %+v with %+v, want host.changed with OS image v0.3.0", s.LastEvent, s.HostStatus)
	}
	// It stays a member, online, as peers change.
	h.src.set(nil)
	h.waitEvent(fleet.TopicRemoved, func(json.RawMessage) bool { return true })
	if snaps := h.status(); len(snaps) != 1 || snaps[0].Host != "mac" || snaps[0].Status != fleet.Online {
		t.Errorf("host.list with no peers left = %+v", snaps)
	}
}

// TestCallSelf runs a method on this server when host.call names this
// machine, as a call on server.sock would, and still refuses host.call
// itself, and any host.call over the tailnet listener.
func TestCallSelf(t *testing.T) {
	h := newHarness(t)
	h.waitPeer("mac", online)

	raw, err := h.call("help.method", rpc.HelpMethodParams{Method: "host.call"})
	var doc rpc.MethodDoc
	if err != nil || json.Unmarshal(raw, &doc) != nil || !doc.Available || doc.UnavailableReason != "" || doc.Capability != "fleet" || doc.Access != "local_only" {
		t.Fatalf("local POST discovery of host.call = %s, %v", raw, err)
	}
	raw, err = h.call("host.call", fleet.CallParams{Hosts: []string{"mac"}, Method: "host.status"})
	if err != nil {
		t.Fatal(err)
	}
	var hs struct {
		Hostname string `json:"hostname"`
		HostID   string `json:"host_id"`
	}
	if err := json.Unmarshal(raw, &hs); err != nil || hs.Hostname != "mac" || hs.HostID != serverStatus(t, h.mac).HostID {
		t.Errorf("host.call mac host.status = %s, %v", raw, err)
	}
	// The caller is still local: server.whoami sees server.sock.
	raw, err = h.call("host.call", fleet.CallParams{Hosts: []string{"mac"}, Method: "server.whoami", Params: json.RawMessage(`null`)})
	if err != nil || !bytes.Contains(raw, []byte(`"admission":"peer_credentials"`)) {
		t.Errorf("host.call mac server.whoami = %s, %v", raw, err)
	}
	// Errors come back as a local call's.
	if _, err := h.call("host.call", fleet.CallParams{Hosts: []string{"mac"}, Method: "server.ping", Params: json.RawMessage(`{"x":1}`)}); codeOf(t, err) != rpc.CodeBadRequest {
		t.Errorf("host.call mac with a bad param = %v, want bad_request", err)
	}
	if _, err := h.call("host.call", fleet.CallParams{Hosts: []string{"mac"}, Method: "host.call", Params: json.RawMessage(`{"hosts":["mac"],"method":"server.ping"}`)}); codeOf(t, err) != rpc.CodeRefused {
		t.Errorf("host.call mac host.call = %v, want refused", err)
	}

	target, err := client.Resolve(context.Background(), h.mac.Tailnet)
	if err != nil {
		t.Fatal(err)
	}
	c := client.New(target)
	defer c.Close()
	if _, err := c.Call(context.Background(), "host.call", json.RawMessage(`{"hosts":["mac"],"method":"server.ping"}`)); codeOf(t, err) != rpc.CodeRefused {
		t.Errorf("host.call to this machine over the tailnet listener = %v, want refused", err)
	}
}

// TestCallSelfOverWS calls this machine through host.call over GET /ws as
// over POST /rpc, as a peer's call would be: events.subscribe and
// provider.register refuse it, and the caller's connection gets no
// subscription.
func TestCallSelfOverWS(t *testing.T) {
	h := newHarness(t)
	h.waitPeer("mac", online)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	local := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "unix", h.mac.Socket)
	}}}
	defer local.CloseIdleConnections()
	conn, _, err := websocket.Dial(ctx, "ws://atelier/ws", &websocket.DialOptions{HTTPClient: local})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	call := func(id int, method string, params any) map[string]json.RawMessage {
		t.Helper()
		req, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.Write(ctx, websocket.MessageText, req); err != nil {
			t.Fatal(err)
		}
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatal(err)
		}
		if string(m["id"]) != fmt.Sprint(id) {
			t.Fatalf("call %d got %s", id, data)
		}
		return m
	}
	var doc rpc.MethodDoc
	if err := json.Unmarshal(call(10, "help.method", rpc.HelpMethodParams{Method: "host.call"})["result"], &doc); err != nil || !doc.Available || doc.Access != "local_only" || !slices.Equal(doc.Transports, []string{"post", "websocket"}) {
		t.Fatalf("local WebSocket discovery of host.call = %+v, %v", doc, err)
	}
	// The inner call sees a local POST, even when the outer call has a WebSocket.
	describe := fleet.CallParams{Hosts: []string{"mac"}, Method: "help.method", Params: json.RawMessage(`{"method":"provider.register"}`)}
	if err := json.Unmarshal(call(11, "host.call", describe)["result"], &doc); err != nil || doc.Available || doc.UnavailableReason != "websocket_required" {
		t.Fatalf("self discovery of provider.register = %+v, %v", doc, err)
	}
	for i, m := range []fleet.CallParams{
		{Hosts: []string{"mac"}, Method: "events.subscribe", Params: json.RawMessage(`{"topics":["*"]}`)},
		{Hosts: []string{"mac"}, Method: "provider.register", Params: json.RawMessage(`{"namespace":"mac","methods":[{"name":"mac.notify","access":"admitted","safety":"mutating","result_schema":{"type":"object"}}]}`)},
	} {
		if r := call(i+1, "host.call", m); !bytes.Contains(r["error"], []byte(`"code":"not_supported"`)) {
			t.Errorf("host.call %s over /ws = %s %s, want not_supported", m.Method, r["result"], r["error"])
		}
	}
	// An event published now would come before the next answer, had the
	// connection subscribed.
	if err := h.mac.Publish("rex.test", map[string]string{"why": "test"}); err != nil {
		t.Fatal(err)
	}
	if r := call(3, "server.ping", struct{}{}); r["result"] == nil {
		t.Errorf("server.ping = %v", r)
	}
}

func TestSleepingSubsetAndReplacement(t *testing.T) {
	ws := testserver.StartWith(t, testserver.Options{Hostname: "ws"})
	p := peerOf("ws", ws)
	p.NodeID = "node1"
	p.Offline = true
	h := newHarness(t, p)
	sleeping := func(s fleet.Snapshot) bool { return s.Status == fleet.Offline }
	if s := h.waitPeer("ws", sleeping); s.LastSeen != nil || s.HostID != "" {
		t.Fatal(s)
	}
	for _, method := range []string{"host.list", "host.list"} {
		raw, err := h.call(method, map[string]any{"hosts": []string{"ws", "absent"}})
		var list fleet.Inventory
		if err != nil || json.Unmarshal(raw, &list) != nil || len(list.Hosts) != 2 || list.Hosts[0].Status != fleet.Unknown || list.Hosts[1].Status != fleet.Offline {
			t.Fatalf("%s %s %v", method, raw, err)
		}
		for _, sel := range []any{nil, []string{}, []string{"ws", "ws"}, []string{""}} {
			if _, err := h.call(method, map[string]any{"hosts": sel}); err == nil {
				t.Fatalf("accepted %v", sel)
			}
		}
	}
	p.Offline = false
	h.src.set(nil, p)
	live := h.waitPeer("ws", online)
	p.Offline = true
	h.src.set(nil, p)
	if s := h.waitPeer("ws", sleeping); s.HostID != live.HostID || s.LastSeen == nil {
		t.Fatal(s)
	}
	h.src.set(errors.New("discovery failed"))
	h.waitEvent(fleet.TopicUpdated, func(d json.RawMessage) bool { return snapshotOf(t, d).Stale })
	p.NodeID = "node2"
	h.src.set(nil, p)
	h.waitEvent(fleet.TopicRemoved, func(d json.RawMessage) bool { return snapshotOf(t, d).HostID == live.HostID })
	if s := h.waitPeer("ws", func(s fleet.Snapshot) bool { return sleeping(s) && !s.Stale }); s.LastSeen != nil || s.HostID != "" || s.HostStatus != nil {
		t.Fatal(s)
	}
	h.src.set(nil, p, p)
	h.waitPeer("ws", func(s fleet.Snapshot) bool { return s.Status == fleet.Ambiguous })
	if _, err := h.call("host.list", fleet.StatusParams{Hosts: []string{"ws"}}); err == nil {
		t.Fatal("ambiguous name accepted")
	}
}

// Hold the periodic poll back. A reconnect can see the new endpoint owner
// before the cached membership knows anything about the reassignment.
func TestReplacementBeforeDiscoveryPoll(t *testing.T) {
	for _, change := range []string{"node", "unavailable", "same_node"} {
		t.Run(change, func(t *testing.T) {
			ws := testserver.Start(t)
			p := peerOf("ws1", ws)
			p.NodeID = "nOld"
			tm := fast
			tm.Interval = time.Hour
			h := newHarnessWith(t, tm, p)
			old := h.waitPeer("ws1", online)
			ws.Stop(t)
			h.waitPeer("ws1", func(s fleet.Snapshot) bool { return s.Status == fleet.Unreachable })
			switch change {
			case "node":
				p.NodeID = "nNew"
				h.src.set(nil, p)
			case "unavailable":
				h.src.set(errors.New("lost discovery"))
			}
			if err := os.Remove(filepath.Join(ws.Dir, "host_id")); err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			replacement := testserver.StartWith(t, testserver.Options{Dir: ws.Dir, Configure: func(s *server.Server) {
				rpc.Register(s.Registry(), rpc.Spec{Name: "fixture.change", Summary: "fixture", Safety: rpc.Mutating}, func(context.Context, struct{}) (int32, error) { return calls.Add(1), nil })
			}})
			if change == "same_node" {
				h.waitEvent(fleet.TopicRemoved, func(d json.RawMessage) bool { return snapshotOf(t, d).HostID == old.HostID })
				h.waitEvent(fleet.TopicAdded, func(d json.RawMessage) bool {
					s := snapshotOf(t, d)
					return s.HostID == replacement.HostID() && s.NodeID == p.NodeID && s.LastEvent == nil
				})
				return
			}
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			for {
				ev, err := h.events.Next(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if ev.Topic != fleet.TopicAdded && ev.Topic != fleet.TopicUpdated {
					continue
				}
				s := snapshotOf(t, ev.Data)
				if s.HostID == replacement.HostID() {
					t.Fatalf("published replacement with old binding: %s", ev.Data)
				}
				if s.Host == "ws1" && s.Status == fleet.Unreachable && strings.Contains(s.LastError, "discovery") {
					break
				}
			}
			if _, err := h.call("host.call", fleet.CallParams{Hosts: []string{"ws1"}, Method: "fixture.change"}); err == nil || calls.Load() != 0 {
				t.Fatalf("replacement called: %v", err)
			}
			if got := h.waitPeer("ws1", func(s fleet.Snapshot) bool { return s.Status == fleet.Unreachable }); got.HostID != old.HostID {
				t.Fatal(got)
			}
		})
	}
}

func TestStaleRelay(t *testing.T) {
	ws := testserver.Start(t)
	p := peerOf("ws1", ws)
	p.NodeID = "n1"
	h := newHarness(t, p)
	h.waitPeer("ws1", online)
	h.src.set(errors.New("discovery failure"))
	h.waitPeer("ws1", func(s fleet.Snapshot) bool { return s.Stale })
	if _, err := h.call("host.call", fleet.CallParams{Hosts: []string{"ws1"}, Method: "server.ping"}); codeOf(t, err) != rpc.CodeRefused {
		t.Fatal(err)
	}
}

func TestSleepWithoutDiscoveryIdentityDropsObservations(t *testing.T) {
	ws := testserver.Start(t)
	p := peerOf("ws1", ws)
	h := newHarness(t, p)
	h.waitPeer("ws1", online)
	p.Offline = true
	h.src.set(nil, p)
	if s := h.waitPeer("ws1", func(s fleet.Snapshot) bool { return s.Status == fleet.Offline }); s.HostID != "" || s.LastSeen != nil || s.HostStatus != nil {
		t.Fatal(s)
	}
}

// A different discovery node can expose a cloned Atelier identity. Even
// an unselected clone appearing after preview must prevent dispatch.
func TestClonedHostBeforeConfirmation(t *testing.T) {
	ws := testserver.Start(t)
	var sends atomic.Int32
	rpc.Register(ws.Registry(), rpc.Spec{Name: "tools.status", Summary: "fixture", Safety: rpc.ReadOnly}, func(_ context.Context, p miseapi.StatusParams) (miseapi.Report, error) {
		if !slices.Equal(p.Tools, []string{"node@20"}) || p.IncludeLatest == nil || *p.IncludeLatest {
			return miseapi.Report{}, rpc.NewError(rpc.CodeBadRequest, "unexpected selection")
		}
		return miseapi.Report{Tools: []miseapi.Row{{Installed: miseapi.Installed{Name: "node", Current: "20.0", Requested: "20"}, Allowed: "20.1"}}}, nil
	})
	job.RegisterStart[miseapi.Result](ws.Registry(), rpc.Spec{Name: "tools.update", Summary: "fixture", Safety: rpc.Mutating}, func(context.Context, miseapi.UpgradeParams) (job.Snapshot, error) {
		sends.Add(1)
		return job.Snapshot{}, rpc.NewError(rpc.CodeRefused, "unexpected change")
	})
	original := peerOf("ws1", ws)
	original.NodeID = "nFirst"
	h := newHarness(t, original)
	h.waitPeer("ws1", online)
	raw, err := h.call("tools.preview", map[string]any{"hosts": []string{"ws1"}, "tools": []string{"node@20"}})
	var plan fleet.Preview
	if err != nil || json.Unmarshal(raw, &plan) != nil || len(plan.Targets) != 1 || !plan.Targets[0].Eligible {
		t.Fatal(err, string(raw))
	}
	clone := peerOf("clone", ws)
	clone.NodeID = "nClone"
	h.src.set(nil, original, clone)
	h.waitPeer("clone", online)
	raw, err = h.call("tools.confirm", fleet.Confirm{Confirm: plan.PreviewID})
	var start job.Snapshot
	if err != nil || json.Unmarshal(raw, &start) != nil {
		t.Fatal(err, string(raw))
	}
	raw, err = h.call("job.wait", job.WaitParams{JobID: start.JobID, Timeout: new("2s")})
	var done job.Waited
	var result fleet.Upgrade
	if err != nil || json.Unmarshal(raw, &done) != nil || json.Unmarshal(done.Result, &result) != nil || len(result.Targets) != 1 || result.Targets[0].Reason != "ambiguous_identity" || result.Targets[0].State != "skipped" || sends.Load() != 0 {
		t.Fatal(err, string(raw), sends.Load())
	}
}

func TestUnknownSubsetDuringDiscoveryFailure(t *testing.T) {
	h := newHarness(t)
	h.waitPeer("mac", online)
	for _, stale := range []bool{true, false} {
		if stale {
			h.src.set(errors.New("discovery unavailable"))
		} else {
			h.src.set(nil)
		}
		testutil.WaitFor(t, time.Second, func() bool {
			raw, err := h.call("host.list", fleet.StatusParams{Hosts: []string{"unknown"}})
			var result fleet.Inventory
			return err == nil && json.Unmarshal(raw, &result) == nil && len(result.Hosts) == 1 && result.Hosts[0].Status == fleet.Unknown && result.Hosts[0].Stale == stale
		})
		for _, method := range []string{"host.list", "host.activity", "tools.compare", "tools.preview"} {
			raw, err := h.call(method, fleet.StatusParams{Hosts: []string{"unknown"}})
			var rows struct {
				Hosts []fleet.ListEntry

				Targets []fleet.ListEntry
			}
			if err != nil || json.Unmarshal(raw, &rows) != nil {
				t.Fatal(method, err, string(raw))
			}
			got := append(rows.Hosts, rows.Targets...)
			if len(got) != 1 || got[0].Host != "unknown" || got[0].Status != fleet.Unknown || got[0].Stale != stale {
				t.Fatal(method, string(raw))
			}
		}
		if s := h.status(); len(s) != 1 || !s[0].Self || s[0].Stale {
			t.Fatal(s)
		}
	}
}

func TestDiscoveredRelayIdentity(t *testing.T) {
	for _, scenario := range []string{"current", "changed_ping", "empty_ping", "older", "older_replaced"} {
		t.Run(scenario, func(t *testing.T) {
			ts := testserver.Start(t)
			status := serverStatus(t, ts)
			older := strings.HasPrefix(scenario, "older")
			var changed atomic.Bool
			var checks, reads atomic.Int32
			if older {
				ts.Registry().Remove("server.status")
				rpc.Register(ts.Registry(), rpc.Spec{Name: "server.status", Summary: "old status", Safety: rpc.ReadOnly}, func(context.Context, struct{}) (server.Status, error) {
					v := status
					v.APIRevision, v.APIMinRevision = 8, 8
					if changed.Load() {
						v.HostID = "other"
					}
					return v, nil
				})
				ts.Registry().Remove("server.ping")
			} else {
				ts.AddCapability("unrelated", func(context.Context) bool { checks.Add(1); return true })
			}
			rpc.Register(ts.Registry(), rpc.Spec{Name: "fixture.read", Summary: "fixture", Safety: rpc.ReadOnly}, func(context.Context, struct{}) (int32, error) { return reads.Add(1), nil })
			p := peerOf("ws1", ts)
			p.NodeID = "node1"
			tm := fast
			tm.Heartbeat = time.Hour
			h := newHarnessWith(t, tm, p)
			h.waitPeer("ws1", online)
			checks.Store(0)
			switch scenario {
			case "changed_ping", "empty_ping":
				ts.Registry().Remove("server.ping")
				rpc.Register(ts.Registry(), rpc.Spec{Name: "server.ping", Summary: "changed identity", Safety: rpc.ReadOnly}, func(context.Context, struct{}) (server.Pong, error) {
					id := "other"
					if scenario == "empty_ping" {
						id = ""
					}
					return server.Pong{Pong: true, HostID: id, InstanceID: status.InstanceID, APIRevision: 9, APIMinRevision: 9}, nil
				})
			case "older_replaced":
				changed.Store(true)
			}
			raw, err := h.call("host.call", fleet.CallParams{Hosts: []string{"ws1"}, Method: "fixture.read"})
			if scenario == "current" || scenario == "older" {
				if err != nil || string(raw) != "1" || checks.Load() != 0 {
					t.Fatalf("read %s %v, %d unrelated probes", raw, err, checks.Load())
				}
			} else if err == nil || reads.Load() != 0 || checks.Load() != 0 {
				t.Fatalf("unverified relay: %s, %v, %d reads, %d probes", raw, err, reads.Load(), checks.Load())
			}
		})
	}
}

// Each server watches both itself and the other server. A list event used
// as input on either side would replace the source event or keep echoing.
func TestTwoListsSettle(t *testing.T) {
	h := newHarness(t)
	linux := testserver.StartWith(t, testserver.Options{Hostname: "linux"})
	h.src.set(nil, peerOf("linux", linux))
	fleet.Register(linux.Server, fleet.Config{Source: func(context.Context) ([]fleet.Peer, error) { return []fleet.Peer{peerOf("mac", h.mac)}, nil }})
	h.waitPeer("linux", online)
	read := func(s *testserver.Server, name string) fleet.Snapshot {
		raw, err := s.Registry().Call(t.Context(), "host.list", json.RawMessage(`{"include_status":true}`))
		var inv fleet.Inventory
		if err == nil && json.Unmarshal(raw, &inv) == nil {
			for _, row := range inv.Hosts {
				if row.Host == name {
					return row
				}
			}
		}
		return fleet.Snapshot{}
	}
	testutil.WaitFor(t, 5*time.Second, func() bool { return read(linux, "mac").Status == fleet.Online })
	if err := linux.Publish("tools.changed", map[string]string{"tool": "node"}); err != nil {
		t.Fatal(err)
	}
	got := h.waitPeer("linux", func(s fleet.Snapshot) bool { return s.LastEvent != nil && s.LastEvent.Topic == "tools.changed" })
	if err := linux.Publish("job.log", map[string]string{"line": "private"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * fast.Heartbeat)
	for _, s := range []*testserver.Server{linux, h.mac} {
		row := read(s, "linux")
		if row.LastEvent == nil || row.LastEvent.Topic != "tools.changed" || !row.LastEvent.Time.Equal(got.LastEvent.Time) {
			t.Fatalf("source change failed to settle: %+v", row.LastEvent)
		}
		if ev := read(s, "mac").LastEvent; ev != nil {
			t.Fatalf("list echoed into source: %+v", ev)
		}
	}
}

func TestNamedSelfChangeRechecksDiscovery(t *testing.T) {
	self := fleet.Peer{Host: "mini", Self: true, NodeID: "nMini", DNSName: "mini.example"}
	tm := fast
	tm.Interval = time.Hour
	h := newHarnessWith(t, tm, self)
	var calls atomic.Int32
	job.RegisterStart[miseapi.Result](h.mac.Registry(), rpc.Spec{Name: "tools.update", Summary: "fixture", Safety: rpc.Mutating}, func(context.Context, miseapi.UpgradeParams) (job.Snapshot, error) {
		calls.Add(1)
		return job.Snapshot{}, rpc.NewError(rpc.CodeUnavailable, "dispatched")
	})
	rpc.Register(h.mac.Registry(), rpc.Spec{Name: "tools.status", Summary: "fixture", Safety: rpc.ReadOnly}, func(context.Context, miseapi.StatusParams) (miseapi.Report, error) {
		return miseapi.Report{Tools: []miseapi.Row{{Installed: miseapi.Installed{Name: "node", Requested: "20", Current: "20.0"}, Allowed: "20.1"}}}, nil
	})
	if m := h.waitPeer("mini", online); m.NodeID != self.NodeID {
		t.Errorf("missing node: %+v", m)
	}
	raw, err := h.call("tools.preview", fleet.PreviewParams{Hosts: []string{"mini"}})
	var plan fleet.Preview
	if err != nil || json.Unmarshal(raw, &plan) != nil || len(plan.Targets) != 1 || !plan.Targets[0].Eligible {
		t.Fatal(err, string(raw))
	}
	for _, peers := range [][]fleet.Peer{
		nil,
		{{Host: "mini", Self: true, NodeID: "replacement", DNSName: self.DNSName}},
		{{Host: "mini", Self: true, NodeID: self.NodeID, DNSName: "mini.other"}},
		{{Host: "other", Self: true, NodeID: self.NodeID}, {Host: "mini", NodeID: "replacement"}},
		{self, {Host: "mini", NodeID: "other"}},
		{self, {Host: "alias", NodeID: self.NodeID}},
	} {
		h.src.set(nil, peers...)
		if _, err := h.call("host.call", fleet.CallParams{Hosts: []string{"mini"}, Method: "tools.update"}); codeOf(t, err) != rpc.CodeRefused || calls.Load() != 0 {
			t.Errorf("%+v: %v, calls %d", peers, err, calls.Load())
		}
	}
	h.src.set(nil)
	raw, err = h.call("tools.confirm", fleet.Confirm{Confirm: plan.PreviewID})
	var accepted job.Snapshot
	if err != nil || json.Unmarshal(raw, &accepted) != nil {
		t.Fatal(string(raw), err)
	}
	raw, err = h.call("job.wait", job.WaitParams{JobID: accepted.JobID, Timeout: new("2s")})
	if err != nil || !bytes.Contains(raw, []byte("membership_changed")) || calls.Load() != 0 {
		t.Fatal(err, string(raw), calls.Load())
	}
	_, err = h.call("host.call", fleet.CallParams{Hosts: []string{fleet.Self}, Method: "tools.update"})
	if calls.Load() != 1 || codeOf(t, err) != rpc.CodeUnavailable {
		t.Fatal(err, calls.Load())
	}
}

func TestRelayRecoveryGuidance(t *testing.T) {
	h := newHarness(t)
	h.waitPeer("mac", online)
	_, err := h.call("host.call", fleet.CallParams{Hosts: []string{"gone"}, Method: "server.ping"})
	if err == nil || rpc.AsError(err).Data.Field != "hosts" {
		t.Fatal(err)
	}
	report := fleet.UnknownAcceptance("mini", "atelier.update", "id", rpc.NewError(rpc.CodeUnavailable, "reply lost"))
	if report.Data.StateCheck != "version" || !strings.Contains(report.Message, `"hosts":["mini"]`) || !strings.Contains(report.Message, "atelier.version") {
		t.Fatal(report)
	}
	for _, method := range []string{"mac_test.validate", "mac_test.pull"} {
		report = fleet.UnknownAcceptance("mini", method, "id", rpc.NewError(rpc.CodeUnavailable, "reply lost"))
		if report.Data.StateCheck != "api call mac_test.status" || report.Data.HostID != "id" || report.Data.Target != "mini" ||
			!strings.Contains(report.Message, "Check job.list and mac_test.status on that Mac's local socket") || strings.Contains(report.Message, "host.call") {
			t.Fatal(report)
		}
	}
}
