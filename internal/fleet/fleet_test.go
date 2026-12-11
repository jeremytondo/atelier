package fleet_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/fleet"
	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/op"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/serviceapi"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
	"github.com/jeremytondo/atelier/internal/version"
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

// newHarness starts mac, subscribes to its fleet.* events, then has it
// follow what src finds.
func newHarness(t *testing.T, peers ...fleet.Peer) *harness {
	t.Helper()
	return newHarnessWith(t, fleet.Timings{
		Interval:    20 * time.Millisecond,
		Heartbeat:   50 * time.Millisecond,
		CallTimeout: 2 * time.Second,
		MinBackoff:  10 * time.Millisecond,
		MaxBackoff:  50 * time.Millisecond,
	}, peers...)
}

// newHarnessWith is newHarness with the fleet's timings tm.
func newHarnessWith(t *testing.T, tm fleet.Timings, peers ...fleet.Peer) *harness {
	t.Helper()
	fleet.SetTimings(t, tm)
	h := &harness{t: t, src: &source{}}
	h.src.set(nil, peers...)
	h.mac = testserver.StartWith(t, testserver.Options{Hostname: "mac", Tailscale: tailnet, WhoIs: fromWS1})
	target, err := client.Resolve(context.Background(), "unix://"+h.mac.Socket)
	if err != nil {
		t.Fatal(err)
	}
	h.client = client.New(target)
	t.Cleanup(h.client.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if h.events, err = h.client.Subscribe(ctx, []string{"fleet.*"}); err != nil {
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
	raw, err := h.call("fleet.status", struct{}{})
	if err != nil {
		h.t.Fatalf("fleet.status: %v", err)
	}
	var st fleet.Status
	if err := json.Unmarshal(raw, &st); err != nil {
		h.t.Fatal(err)
	}
	return st.Peers
}

// waitPeer waits until fleet.status reports the peer named host so that
// ok holds, and returns its snapshot.
func (h *harness) waitPeer(host string, ok func(fleet.Snapshot) bool) fleet.Snapshot {
	h.t.Helper()
	var got fleet.Snapshot
	testutil.WaitFor(h.t, 10*time.Second, func() bool {
		raw, err := h.call("fleet.status", struct{}{})
		if err != nil {
			return false
		}
		var st fleet.Status
		if err := json.Unmarshal(raw, &st); err != nil {
			h.t.Fatal(err)
		}
		for _, s := range st.Peers {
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
		if !slices.Contains(s.Capabilities, "server") || !slices.Contains(s.Capabilities, "op") {
			t.Errorf("%s capabilities = %v", name, s.Capabilities)
		}
		if s.HostStatus == nil || s.HostStatus.Hostname != name || s.HostStatus.HostID != want.HostID {
			t.Errorf("%s host_status = %+v", name, s.HostStatus)
		}
		if s.Endpoint != "unix://"+ts.Socket || s.DNSName != name+".example.ts.net" || s.LastSeen == nil || s.LastError != "" {
			t.Errorf("%s snapshot = %+v", name, s)
		}
	}

	// fleet.status is sorted, with this machine among its peers, and
	// filters by host.
	if hosts := hostsOf(h.status()); !slices.Equal(hosts, []string{"mac", "vm1", "ws1"}) {
		t.Errorf("fleet.status hosts = %v, want [mac vm1 ws1]", hosts)
	}
	raw, err := h.call("fleet.status", fleet.StatusParams{Host: "ws1"})
	if err != nil {
		t.Fatal(err)
	}
	var one fleet.Status
	if err := json.Unmarshal(raw, &one); err != nil || len(one.Peers) != 1 || one.Peers[0].Host != "ws1" {
		t.Errorf("fleet.status {host: ws1} = %s, %v", raw, err)
	}
	if !bytes.Contains(raw, []byte(`"commit":"`+ws1Commit+`"`)) || !bytes.Contains(raw, []byte(`"dirty":false`)) {
		t.Errorf("fleet.status {host: ws1} JSON should carry commit and explicit dirty:false, got %s", raw)
	}
	vmRaw, err := h.call("fleet.status", fleet.StatusParams{Host: "vm1"})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(vmRaw, []byte(`"commit":"`+vm1Commit+`"`)) || !bytes.Contains(vmRaw, []byte(`"dirty":true`)) {
		t.Errorf("fleet.status {host: vm1} JSON should carry commit and explicit dirty:true, got %s", vmRaw)
	}
	if _, err := h.call("fleet.status", fleet.StatusParams{Host: "nope"}); codeOf(t, err) != rpc.CodeNotFound {
		t.Errorf("fleet.status {host: nope} = %v, want not_found", err)
	}

	raw, err = h.call("fleet.list", struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	var list fleet.List
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Peers) != 3 || list.Peers[0].Host != "mac" || !list.Peers[0].Self || list.Peers[1].Host != "vm1" || list.Peers[1].Self ||
		list.Peers[1].Status != fleet.Online || list.Peers[2].InstanceID != serverStatus(t, ws1).InstanceID {
		t.Errorf("fleet.list = %s", raw)
	}

	// This machine was announced first, then the peers as they were found,
	// then as they came online.
	added := []string{}
	for len(added) < 3 {
		s := snapshotOf(t, h.waitEvent(fleet.TopicAdded, func(json.RawMessage) bool { return true }))
		added = append(added, s.Host)
	}
	if added[0] != "mac" || !slices.Contains(added, "ws1") || !slices.Contains(added, "vm1") {
		t.Errorf("fleet.peer.added for %v", added)
	}
	h.waitEvent(fleet.TopicUpdated, func(d json.RawMessage) bool { return online(snapshotOf(t, d)) })
}

func TestEventPropagation(t *testing.T) {
	ws1 := testserver.StartWith(t, testserver.Options{Hostname: "ws1"})
	h := newHarness(t, peerOf("ws1", ws1))
	h.waitPeer("ws1", online)

	// An op's log lines aren't followed; its progress is.
	if err := ws1.Publish("op.log", map[string]string{"op_id": "op_1", "kind": "log", "line": "hello"}); err != nil {
		t.Fatal(err)
	}
	if err := ws1.Publish("op.event", map[string]string{"op_id": "op_1", "kind": "progress", "phase": "staging"}); err != nil {
		t.Fatal(err)
	}
	data := h.waitEvent(fleet.TopicUpdated, func(d json.RawMessage) bool {
		s := snapshotOf(t, d)
		return s.LastEvent != nil && s.LastEvent.Topic == "op.event"
	})
	s := snapshotOf(t, data)
	if s.Host != "ws1" || !bytes.Contains(s.LastEvent.Data, []byte(`"phase":"staging"`)) {
		t.Errorf("the first fleet.peer.updated for an op.event = %s, want its progress", data)
	}
	got := h.waitPeer("ws1", func(s fleet.Snapshot) bool { return s.LastEvent != nil && s.LastEvent.Topic == "op.event" })
	if !bytes.Contains(got.LastEvent.Data, []byte("staging")) {
		t.Errorf("cached last_event = %+v", got.LastEvent)
	}

	// The peer's fleet.* events aren't followed, so fleets that follow each
	// other can't echo each other's events.
	if err := ws1.Publish("fleet.peer.updated", map[string]string{"host": "loop"}); err != nil {
		t.Fatal(err)
	}
	if err := ws1.Publish("host.changed", map[string]string{"why": "test"}); err != nil {
		t.Fatal(err)
	}
	data = h.waitEvent(fleet.TopicUpdated, func(d json.RawMessage) bool {
		s := snapshotOf(t, d)
		return s.LastEvent != nil && s.LastEvent.Topic != "op.event"
	})
	if s := snapshotOf(t, data); s.LastEvent.Topic != "host.changed" {
		t.Errorf("the event after op.event was %s, want host.changed", s.LastEvent.Topic)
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
	if _, err := h.call("fleet.call", fleet.CallParams{Host: "ws1", Method: "server.ping"}); codeOf(t, err) != rpc.CodeUnavailable {
		t.Errorf("fleet.call to an unreachable peer = %v, want unavailable", err)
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
		t.Errorf("fleet.peer.restarted = %+v", restarted)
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
		t.Errorf("fleet.peer.removed = %s", data)
	}
	if hosts := hostsOf(h.status()); !slices.Equal(hosts, []string{"mac", "ws1"}) {
		t.Errorf("fleet.status after vm1 left = %v", hosts)
	}

	// Discovery failing keeps the peers already known, and this machine.
	h.src.set(errors.New("tailscale is away"))
	time.Sleep(60 * time.Millisecond)
	if hosts := hostsOf(h.status()); !slices.Equal(hosts, []string{"mac", "ws1"}) {
		t.Errorf("fleet.status while discovery fails = %v", hosts)
	}

	// Discovery never makes this machine its own peer.
	h.src.set(nil, peerOf("ws1", ws1), fleet.Peer{Host: "mac", Target: "unix://" + h.mac.Socket})
	time.Sleep(60 * time.Millisecond)
	if snaps := h.status(); !slices.Equal(hostsOf(snaps), []string{"mac", "ws1"}) || !snaps[0].Self || snaps[0].Endpoint != "local" {
		t.Errorf("fleet.status with this machine discovered = %+v", snaps)
	}
}

func TestNotSupportedUntilDiscovered(t *testing.T) {
	fleet.SetTimings(t, fleet.Timings{Interval: time.Hour})
	mac := testserver.Start(t)
	fleet.Register(mac.Server, fleet.Config{
		Source: func(context.Context) ([]fleet.Peer, error) { return nil, errors.New("no tailscale") },
	})
	for _, m := range []string{"fleet.list", "fleet.status", "fleet.call"} {
		_, err := mac.Registry().Call(context.Background(), m, json.RawMessage(`{"host":"ws1","method":"server.ping"}`))
		if m != "fleet.call" {
			_, err = mac.Registry().Call(context.Background(), m, nil)
		}
		if codeOf(t, err) != rpc.CodeNotSupported {
			t.Errorf("%s without discovery = %v, want not_supported", m, err)
		}
	}
}

func TestReady(t *testing.T) {
	h := newHarness(t)
	h.waitEvent(fleet.TopicReady, func(json.RawMessage) bool { return true })
	// fleet.* is live by the time fleet.ready is sent, with this machine
	// and no peers.
	if snaps := h.status(); len(snaps) != 1 || snaps[0].Host != "mac" || !snaps[0].Self {
		t.Errorf("fleet.status = %+v, want only this machine", snaps)
	}

	// Only the first discovery publishes it.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	for {
		ev, err := h.events.Next(ctx)
		if err != nil {
			break
		}
		if ev.Topic == fleet.TopicReady {
			t.Fatal("fleet.ready was published again")
		}
	}
}

func TestCall(t *testing.T) {
	ws1 := testserver.StartWith(t, testserver.Options{Hostname: "ws1"})
	h := newHarness(t, peerOf("ws1", ws1))
	h.waitPeer("ws1", online)

	raw, err := h.call("fleet.call", fleet.CallParams{Host: "ws1", Method: "host.status"})
	if err != nil {
		t.Fatal(err)
	}
	var hs struct {
		Hostname string `json:"hostname"`
		HostID   string `json:"host_id"`
	}
	if err := json.Unmarshal(raw, &hs); err != nil || hs.Hostname != "ws1" || hs.HostID != serverStatus(t, ws1).HostID {
		t.Errorf("fleet.call host.status = %s, %v", raw, err)
	}
	raw, err = h.call("fleet.call", fleet.CallParams{Host: "ws1", Method: "help.method", Params: json.RawMessage(`{"method":"server.ping"}`)})
	if err != nil || !bytes.Contains(raw, []byte(`"name":"server.ping"`)) {
		t.Errorf("fleet.call help.method = %s, %v", raw, err)
	}

	// The peer's errors come back unchanged.
	for name, tt := range map[string]struct {
		params fleet.CallParams
		want   rpc.Error
	}{
		"unknown method": {fleet.CallParams{Host: "ws1", Method: "nope.nope"}, rpc.Error{Code: -32601, Message: "unknown method \"nope.nope\"; see `atelier api list`", Data: rpc.ErrorData{Code: rpc.CodeNotFound}}},
		"bad params":     {fleet.CallParams{Host: "ws1", Method: "server.ping", Params: json.RawMessage(`{"x":1}`)}, rpc.Error{Code: -32602, Message: "unknown field \"x\"; see `atelier api describe server.ping`", Data: rpc.ErrorData{Code: rpc.CodeBadRequest, Field: "x"}}},
		"not supported":  {fleet.CallParams{Host: "ws1", Method: "events.subscribe", Params: json.RawMessage(`{"topics":["*"]}`)}, rpc.Error{Code: -32005, Message: "events.subscribe only works over GET /ws", Data: rpc.ErrorData{Code: rpc.CodeNotSupported}}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := h.call("fleet.call", tt.params)
			var e *rpc.Error
			if !errors.As(err, &e) || *e != tt.want {
				t.Errorf("fleet.call = %#v, want %#v", err, tt.want)
			}
		})
	}

	// And fleet.call's own.
	for name, tt := range map[string]struct {
		params fleet.CallParams
		code   rpc.ErrorCode
	}{
		"unknown host": {fleet.CallParams{Host: "nope", Method: "server.ping"}, rpc.CodeNotFound},
		"no host":      {fleet.CallParams{Method: "server.ping"}, rpc.CodeBadRequest},
		"no method":    {fleet.CallParams{Host: "ws1"}, rpc.CodeBadRequest},
		"recursion":    {fleet.CallParams{Host: "ws1", Method: "fleet.call"}, rpc.CodeRefused},
		"array params": {fleet.CallParams{Host: "ws1", Method: "server.ping", Params: json.RawMessage(`[1]`)}, rpc.CodeBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := h.call("fleet.call", tt.params); codeOf(t, err) != tt.code {
				t.Errorf("fleet.call = %v, want %s", err, tt.code)
			}
		})
	}

}

// TestCallRefusedOverTailnet checks fleet.call can't be relayed through the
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
	_, err = c.Call(context.Background(), "fleet.call", json.RawMessage(`{"host":"ws1","method":"server.ping"}`))
	if code := codeOf(t, err); code != rpc.CodeRefused {
		t.Errorf("fleet.call over the tailnet listener = %v, want refused", err)
	}
	if result, err := c.Call(context.Background(), "fleet.status", nil); err != nil || !bytes.Contains(result, []byte(`"host":"ws1"`)) {
		t.Errorf("fleet.status over the tailnet listener = %s, %v", result, err)
	}
}

// TestStatusLatency checks fleet.status answers from memory: its median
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
		raw, err := reg.Call(context.Background(), "fleet.status", nil)
		times[i] = time.Since(start)
		if err != nil || !bytes.Contains(raw, []byte(`"host":"vm1"`)) {
			t.Fatalf("fleet.status = %s, %v", raw, err)
		}
	}
	sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
	if median := times[n/2]; median >= time.Millisecond {
		t.Errorf("fleet.status median = %s, want under 1ms", median)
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
// on hydration and refreshed on heartbeat, publishing fleet.peer.updated when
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
	_, err := h.call("fleet.call", fleet.CallParams{Host: "ws1", Method: "test.big"})
	if codeOf(t, err) != rpc.CodeUnavailable || !strings.Contains(err.Error(), "more than") {
		t.Errorf("fleet.call for 2 MiB = %v, want unavailable for its size", err)
	}
}

// TestChattyPeerOp checks a peer's op that logs lines as fast as it can
// doesn't knock the peer offline: its log lines aren't followed.
func TestChattyPeerOp(t *testing.T) {
	ws1 := testserver.StartWith(t, testserver.Options{Hostname: "ws1"})
	h := newHarness(t, peerOf("ws1", ws1))
	h.waitPeer("ws1", online)
	snap, err := ws1.Ops().Start("test.chatty", func(ctx context.Context, o *op.Op) (any, error) {
		return nil, o.Exec(ctx, "seq", "1", "600")
	})
	if err != nil {
		t.Fatal(err)
	}
	h.waitEvent(fleet.TopicUpdated, func(d json.RawMessage) bool {
		s := snapshotOf(t, d)
		if s.Status != fleet.Online {
			t.Fatalf("ws1 went %s during a chatty op: %s", s.Status, s.LastError)
		}
		if s.LastEvent != nil && s.LastEvent.Topic == op.LogTopic {
			t.Fatalf("followed a log line: %s", s.LastEvent.Data)
		}
		return s.LastEvent != nil && bytes.Contains(s.LastEvent.Data, []byte(`"op_id":"`+snap.OpID+`","kind":"done"`))
	})
}

// TestCallReachesProvider checks fleet.call reaches a method a local client
// provides on the peer, such as Atelier.app's mac.*.
func TestCallReachesProvider(t *testing.T) {
	ws1 := testserver.StartWith(t, testserver.Options{Hostname: "ws1"})
	h := newHarness(t, peerOf("ws1", ws1))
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
	write(`{"jsonrpc":"2.0","id":1,"method":"provider.register","params":{"namespace":"mac","methods":[{"name":"mac.notify","safety":"mutating","params_schema":{"type":"object","properties":{"title":{"type":"string"}},"required":["title"]}}]}}`)
	if m := read(); m["error"] != nil {
		t.Fatalf("provider.register = %s", m["error"])
	}

	type answer struct {
		raw json.RawMessage
		err error
	}
	done := make(chan answer, 1)
	go func() {
		raw, err := h.call("fleet.call", fleet.CallParams{Host: "ws1", Method: "mac.notify", Params: json.RawMessage(`{"title":"build done"}`)})
		done <- answer{raw, err}
	}()
	req := read()
	if string(req["method"]) != `"mac.notify"` || string(req["params"]) != `{"title":"build done"}` {
		t.Errorf("forwarded %v", req)
	}
	write(`{"jsonrpc":"2.0","id":` + string(req["id"]) + `,"result":{"delivered":true}}`)
	if a := <-done; a.err != nil || string(a.raw) != `{"delivered":true}` {
		t.Errorf("fleet.call mac.notify = %s, %v", a.raw, a.err)
	}
}

// TestSelf checks this machine is a member of the fleet with no peers: it's
// published once as fleet.peer.added, right after fleet.ready, and listed
// and snapshotted, flagged self, always online, at endpoint local.
func TestSelf(t *testing.T) {
	h := newHarness(t)
	// The first fleet events are fleet.ready, then this machine.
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
		t.Fatalf("first fleet events = %s, %s; want fleet.ready, fleet.peer.added", first[0].Topic, first[1].Topic)
	}
	want := serverStatus(t, h.mac)
	if s := snapshotOf(t, first[1].Data); s.Host != "mac" || !s.Self || s.Status != fleet.Online || s.InstanceID != want.InstanceID {
		t.Errorf("fleet.peer.added = %s", first[1].Data)
	}
	if !bytes.Contains(first[1].Data, []byte(`"self":true`)) {
		t.Errorf("fleet.peer.added JSON = %s, want self:true", first[1].Data)
	}

	raw, err := h.call("fleet.list", struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	var list fleet.List
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Peers) != 1 {
		t.Fatalf("fleet.list = %s, want this machine", raw)
	}
	if e := list.Peers[0]; e.Host != "mac" || !e.Self || e.Endpoint != "local" || e.Status != fleet.Online ||
		e.DNSName != "mac.example.ts.net" || e.InstanceID != want.InstanceID || e.LastSeen == nil || e.LastError != "" {
		t.Errorf("fleet.list = %s", raw)
	}

	// Asked for by name, as any other member.
	raw, err = h.call("fleet.status", fleet.StatusParams{Host: "mac"})
	if err != nil {
		t.Fatal(err)
	}
	var st fleet.Status
	if err := json.Unmarshal(raw, &st); err != nil || len(st.Peers) != 1 {
		t.Fatalf("fleet.status {host: mac} = %s, %v", raw, err)
	}
	s := st.Peers[0]
	if !s.Self || s.HostID != want.HostID || s.APIRevision != want.APIRevision || s.AtelierVersion != want.AtelierVersion ||
		s.Commit != want.Commit || s.HostStatus == nil || s.HostStatus.Hostname != "mac" {
		t.Errorf("fleet.status {host: mac} = %s", raw)
	}
	// Its capabilities are refreshed once fleet.* is live, to list fleet.
	h.waitPeer("mac", func(s fleet.Snapshot) bool { return slices.Contains(s.Capabilities, "fleet") })
}

// TestSelfFollowsEvents keeps this machine's snapshot current from the
// events its own server publishes, each change published as
// fleet.peer.updated, without following its fleet.* events.
func TestSelfFollowsEvents(t *testing.T) {
	ws1 := testserver.StartWith(t, testserver.Options{Hostname: "ws1"})
	h := newHarness(t, peerOf("ws1", ws1))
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
		t.Errorf("fleet.peer.updated for mac's service.versions = %+v", s)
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

	// Its own fleet.* events aren't followed, so they can't loop; a host.*
	// event after one is the next it sees, with host.status read again.
	if err := h.mac.Publish("fleet.peer.updated", map[string]string{"host": "loop"}); err != nil {
		t.Fatal(err)
	}
	if err := h.mac.Publish("host.changed", map[string]string{"why": "test"}); err != nil {
		t.Fatal(err)
	}
	s = snapshotOf(t, h.waitEvent(fleet.TopicUpdated, func(d json.RawMessage) bool {
		s := snapshotOf(t, d)
		return s.Self && s.LastEvent != nil && s.LastEvent.Topic != serviceapi.TopicVersions
	}))
	if s.LastEvent.Topic != "host.changed" || s.HostStatus == nil || s.HostStatus.Hostname != "mac" {
		t.Errorf("the event after service.versions was %+v, want host.changed", s.LastEvent)
	}
	// It stays a member, online, as peers change.
	h.src.set(nil)
	h.waitEvent(fleet.TopicRemoved, func(json.RawMessage) bool { return true })
	if snaps := h.status(); len(snaps) != 1 || snaps[0].Host != "mac" || snaps[0].Status != fleet.Online {
		t.Errorf("fleet.status with no peers left = %+v", snaps)
	}
}

// TestCallSelf runs a method on this server when fleet.call names this
// machine, as a call on server.sock would, and still refuses fleet.call
// itself, and any fleet.call over the tailnet listener.
func TestCallSelf(t *testing.T) {
	h := newHarness(t)
	h.waitPeer("mac", online)

	raw, err := h.call("fleet.call", fleet.CallParams{Host: "mac", Method: "host.status"})
	if err != nil {
		t.Fatal(err)
	}
	var hs struct {
		Hostname string `json:"hostname"`
		HostID   string `json:"host_id"`
	}
	if err := json.Unmarshal(raw, &hs); err != nil || hs.Hostname != "mac" || hs.HostID != serverStatus(t, h.mac).HostID {
		t.Errorf("fleet.call mac host.status = %s, %v", raw, err)
	}
	// The caller is still local: server.whoami sees server.sock.
	raw, err = h.call("fleet.call", fleet.CallParams{Host: "mac", Method: "server.whoami", Params: json.RawMessage(`null`)})
	if err != nil || !bytes.Contains(raw, []byte(`"admission":"peer_credentials"`)) {
		t.Errorf("fleet.call mac server.whoami = %s, %v", raw, err)
	}
	// Errors come back as a local call's.
	if _, err := h.call("fleet.call", fleet.CallParams{Host: "mac", Method: "server.ping", Params: json.RawMessage(`{"x":1}`)}); codeOf(t, err) != rpc.CodeBadRequest {
		t.Errorf("fleet.call mac with a bad param = %v, want bad_request", err)
	}
	if _, err := h.call("fleet.call", fleet.CallParams{Host: "mac", Method: "fleet.call", Params: json.RawMessage(`{"host":"mac","method":"server.ping"}`)}); codeOf(t, err) != rpc.CodeRefused {
		t.Errorf("fleet.call mac fleet.call = %v, want refused", err)
	}

	target, err := client.Resolve(context.Background(), h.mac.Tailnet)
	if err != nil {
		t.Fatal(err)
	}
	c := client.New(target)
	defer c.Close()
	if _, err := c.Call(context.Background(), "fleet.call", json.RawMessage(`{"host":"mac","method":"server.ping"}`)); codeOf(t, err) != rpc.CodeRefused {
		t.Errorf("fleet.call to this machine over the tailnet listener = %v, want refused", err)
	}
}
