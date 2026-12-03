// Package fleet serves fleet.*: the other Atelier servers on the tailnet,
// seen from this one.
//
// Register follows the peers a Source finds, Tailscale's by default, keeping
// one connection to each: it hydrates the peer's snapshot with
// server.status and host.status, then follows its events over /ws and folds
// them into an in-memory cache. fleet.list and fleet.status answer from that
// cache, without touching the network, and every change to it is published
// on the local bus as a fleet.peer.* event. fleet.call forwards any method to
// a peer, for local callers only.
package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/host"
	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/op"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
)

// Capability is fleet.*'s capability, live once the Source has answered.
const Capability = "fleet"

// The topics of the events the fleet publishes.
const (
	TopicAdded     = "fleet.peer.added"
	TopicUpdated   = "fleet.peer.updated"
	TopicRemoved   = "fleet.peer.removed"
	TopicRestarted = "fleet.peer.restarted"
)

// topics are the topic filters followed on each peer. They never include
// fleet.*: two servers that follow each other would otherwise echo each
// other's fleet events forever.
var topics = []string{"host.*", "op.*", "os.*", "mise.*", "service.*", "rex.*", "t3.*"}

// Peer is a server a Source found.
type Peer struct {
	// Host is the peer's short name, such as ws1, which fleet.* calls it by.
	Host string
	// DNSName is its MagicDNS name, if it has one.
	DNSName string
	// Target is how to reach it, as client.Resolve takes it: an https://
	// URL, or unix:///path in tests.
	Target string
}

// Source finds the peers to follow. It's asked every Config.Interval.
type Source func(ctx context.Context) ([]Peer, error)

// tailscaleSource finds the peers on the tailnet that read reports: the
// online Linux and macOS machines owned by the user who owns this one,
// reached through Tailscale Serve on client.ServePort.
func tailscaleSource(read func(context.Context) (tailscale.Status, error)) Source {
	return func(ctx context.Context) ([]Peer, error) {
		st, err := read(ctx)
		if err != nil {
			return nil, err
		}
		if !st.Running() {
			return nil, fmt.Errorf("tailscale isn't running (its state is %q)", st.BackendState)
		}
		if _, ok := st.Owner(); !ok {
			return nil, errors.New("this machine has no owner on the tailnet, so it has no fleet")
		}
		return peersOf(st), nil
	}
}

func peersOf(st tailscale.Status) []Peer {
	peers := []Peer{}
	for _, n := range st.OwnedPeers() {
		if n.OS != "linux" && n.OS != "macOS" {
			continue
		}
		dns := strings.TrimSuffix(n.DNSName, ".")
		name, _, _ := strings.Cut(dns, ".")
		if name == "" {
			continue
		}
		peers = append(peers, Peer{Host: name, DNSName: dns, Target: "https://" + dns + ":" + client.ServePort})
	}
	return peers
}

// Config configures the fleet. Zero values take their defaults.
type Config struct {
	// Source finds the peers: the tailnet's, from tailscale status, by
	// default.
	Source Source
	// Interval is how often the Source is asked; 30s by default.
	Interval time.Duration
	// Heartbeat is how often a connected peer is pinged, to notice one that
	// vanished without closing its connection; 30s by default.
	Heartbeat time.Duration
	// CallTimeout bounds discovering, connecting, hydrating and each ping;
	// 10s by default. It doesn't bound fleet.call, which the caller's
	// context does.
	CallTimeout time.Duration
	// MinBackoff and MaxBackoff bound the wait before reconnecting to a
	// peer, which doubles after each failure, with jitter; 1s and 60s by
	// default.
	MinBackoff, MaxBackoff time.Duration
	// Logger defaults to discarding.
	Logger *slog.Logger
}

func (c *Config) defaults() {
	if c.Source == nil {
		c.Source = tailscaleSource(tailscale.ReadStatus)
	}
	if c.Interval <= 0 {
		c.Interval = 30 * time.Second
	}
	if c.Heartbeat <= 0 {
		c.Heartbeat = 30 * time.Second
	}
	if c.CallTimeout <= 0 {
		c.CallTimeout = 10 * time.Second
	}
	if c.MinBackoff <= 0 {
		c.MinBackoff = time.Second
	}
	if c.MaxBackoff < c.MinBackoff {
		c.MaxBackoff = max(60*time.Second, c.MinBackoff)
	}
	if c.Logger == nil {
		c.Logger = slog.New(slog.DiscardHandler)
	}
}

// State is a peer's connection state.
type State string

const (
	// Connecting: found, and not yet reached.
	Connecting State = "connecting"
	// Online: connected, its snapshot hydrated and its events followed.
	Online State = "online"
	// Unreachable: the last attempt to reach it failed; last_error says
	// why. It's retried with backoff.
	Unreachable State = "unreachable"
)

// Event is the last event a peer sent.
type Event struct {
	Topic string          `json:"topic" doc:"The event's topic on the peer, such as op.event."`
	Time  time.Time       `json:"time" doc:"When the peer published it."`
	Data  json.RawMessage `json:"data" doc:"The event's payload, as the peer sent it."`
}

// Snapshot is what this server knows about a peer.
type Snapshot struct {
	Host           string       `json:"host" doc:"The peer's short name, such as ws1, which fleet.status and fleet.call take."`
	DNSName        string       `json:"dns_name,omitempty" doc:"The peer's MagicDNS name."`
	Endpoint       string       `json:"endpoint" doc:"Where this server reaches the peer, such as https://ws1.tailnet.ts.net:8443."`
	Status         State        `json:"status" doc:"online, connecting or unreachable."`
	HostID         string       `json:"host_id,omitempty" doc:"The peer's stable host_id, once reached."`
	InstanceID     string       `json:"instance_id,omitempty" doc:"The peer server's instance_id; it changes when the peer restarts."`
	APIRevision    int          `json:"api_revision,omitempty" doc:"The API revision the peer speaks."`
	Capabilities   []string     `json:"capabilities,omitempty" doc:"The peer's capabilities, as its server.status lists them for this server."`
	AtelierVersion string       `json:"atelier_version,omitempty"`
	LastSeen       *time.Time   `json:"last_seen,omitempty" doc:"When the peer last answered or sent an event."`
	LastError      string       `json:"last_error,omitempty" doc:"Why the peer is unreachable."`
	HostStatus     *host.Status `json:"host_status,omitempty" doc:"The peer's host.status, refreshed on each host.* event it sends."`
	LastEvent      *Event       `json:"last_event,omitempty" doc:"The last event the peer sent."`
}

// Restarted is a fleet.peer.restarted event's data.
type Restarted struct {
	Host               string `json:"host"`
	PreviousInstanceID string `json:"previous_instance_id"`
	InstanceID         string `json:"instance_id"`
}

// manager follows a server's peers.
type manager struct {
	cfg     Config
	log     *slog.Logger
	publish func(topic string, data any) error

	// discovered is set once the Source has answered.
	discovered atomic.Bool

	// mu guards peers and their snapshots. Changes publish their events
	// while holding it, so the events are in the order of the changes.
	mu    sync.RWMutex
	peers map[string]*peer
	// followers are the peers' goroutines.
	followers sync.WaitGroup
}

// peer is a peer being followed.
type peer struct {
	client *client.Client
	cancel context.CancelFunc
	target string
	snap   Snapshot
}

// Register adds fleet.* to srv and follows the peers cfg.Source finds, until
// srv shuts down. fleet.*'s capability is live once the Source has answered.
func Register(srv *server.Server, cfg Config) {
	f := newManager(cfg, srv.Publish)
	srv.AddCapability(Capability, func(context.Context) bool { return f.discovered.Load() })
	f.register(srv.Registry())
	srv.Go(f.run)
}

// newManager returns a manager that publishes its events with publish. run
// starts it.
func newManager(cfg Config, publish func(topic string, data any) error) *manager {
	cfg.defaults()
	return &manager{cfg: cfg, log: cfg.Logger, publish: publish, peers: map[string]*peer{}}
}

// run discovers peers every Interval and follows them until ctx is done,
// then waits for the peers' connections to close.
func (f *manager) run(ctx context.Context) {
	defer f.followers.Wait()
	ticker := time.NewTicker(f.cfg.Interval)
	defer ticker.Stop()
	var lastErr string
	for {
		dctx, cancel := context.WithTimeout(ctx, f.cfg.CallTimeout)
		peers, err := f.cfg.Source(dctx)
		cancel()
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			// Keep following the peers already known: discovery failing
			// says nothing about them.
			if err.Error() != lastErr {
				f.log.Warn("fleet: can't discover peers", "err", err)
			}
			lastErr = err.Error()
		default:
			lastErr = ""
			// Live before sync publishes, so no one sees a peer's events
			// while fleet.* still answers not_supported.
			f.discovered.Store(true)
			f.sync(ctx, peers)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// sync follows the peers found and stops following the ones gone. Only run
// calls it, so f.peers doesn't change between its reading and its locking.
func (f *manager) sync(ctx context.Context, found []Peer) {
	want := map[string]Peer{}
	for _, p := range found {
		if p.Host != "" {
			want[p.Host] = p
		}
	}
	// Resolve the new peers' targets before locking, so reads of the cache
	// never wait on it.
	resolved := map[string]resolution{}
	f.mu.RLock()
	for name, w := range want {
		if p, ok := f.peers[name]; !ok || p.target != w.Target {
			resolved[name] = resolution{}
		}
	}
	f.mu.RUnlock()
	for name := range resolved {
		rctx, cancel := context.WithTimeout(ctx, f.cfg.CallTimeout)
		target, err := client.Resolve(rctx, want[name].Target)
		cancel()
		resolved[name] = resolution{target, err}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for name, p := range f.peers {
		if w, ok := want[name]; !ok || w.Target != p.target {
			f.removeLocked(name, p)
		}
	}
	for name, r := range resolved {
		f.addLocked(ctx, want[name], r)
	}
}

// resolution is a peer's resolved target, or why it didn't resolve.
type resolution struct {
	target client.Target
	err    error
}

func (f *manager) addLocked(ctx context.Context, w Peer, r resolution) {
	p := &peer{target: w.Target, snap: Snapshot{Host: w.Host, DNSName: w.DNSName, Endpoint: w.Target, Status: Connecting}}
	target, err := r.target, r.err
	if err != nil {
		// A target that can't resolve won't later; there's nothing to retry.
		p.snap.Status, p.snap.LastError = Unreachable, err.Error()
		f.peers[w.Host] = p
		f.publishLocked(TopicAdded, p.snap)
		return
	}
	p.client = client.New(target)
	p.snap.Endpoint = target.Endpoint
	pctx, cancel := context.WithCancel(ctx)
	p.cancel = cancel
	f.peers[w.Host] = p
	f.log.Info("fleet: following a peer", "host", w.Host, "endpoint", target.Endpoint)
	f.publishLocked(TopicAdded, p.snap)
	f.followers.Go(func() { f.follow(pctx, p) })
}

func (f *manager) removeLocked(name string, p *peer) {
	delete(f.peers, name)
	if p.cancel != nil {
		p.cancel()
	}
	f.log.Info("fleet: no longer following a peer", "host", name)
	f.publishLocked(TopicRemoved, p.snap)
}

func (f *manager) publishLocked(topic string, data any) {
	if err := f.publish(topic, data); err != nil {
		f.log.Warn("fleet: publishing an event", "topic", topic, "err", err)
	}
}

// update changes p's snapshot with change, if p is still followed, and
// publishes fleet.peer.updated if change reports it changed something.
func (f *manager) update(p *peer, change func(s *Snapshot) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.peers[p.snap.Host] != p {
		return // removed; its goroutine is on its way out
	}
	if change(&p.snap) {
		f.publishLocked(TopicUpdated, p.snap)
	}
}

// follow keeps a connection to p until ctx is done, reconnecting with
// backoff whenever it's lost.
func (f *manager) follow(ctx context.Context, p *peer) {
	defer p.client.Close()
	backoff := f.cfg.MinBackoff
	for {
		hydrated, err := f.session(ctx, p)
		if ctx.Err() != nil {
			return
		}
		if hydrated {
			backoff = f.cfg.MinBackoff
		}
		f.unreachable(p, err)
		// Wait between half the backoff and all of it, so peers that went
		// away together don't all come back at once.
		wait := backoff/2 + rand.N(backoff/2+1)
		backoff = min(backoff*2, f.cfg.MaxBackoff)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// session connects to p, hydrates its snapshot and follows its events until
// the connection is lost, reporting whether it got as far as hydrating, and
// why it ended.
func (f *manager) session(ctx context.Context, p *peer) (hydrated bool, err error) {
	sctx, cancel := context.WithCancelCause(ctx)
	var heartbeat sync.WaitGroup
	defer heartbeat.Wait()
	defer cancel(nil)

	// Subscribe before hydrating, so no event between the two is missed.
	setup, cancelSetup := context.WithTimeout(sctx, f.cfg.CallTimeout)
	defer cancelSetup()
	stream, err := p.client.Subscribe(setup, topics)
	if err != nil {
		return false, err
	}
	// Close without the closing handshake, which a peer that went silent
	// would never answer.
	defer stream.CloseNow()
	st, err := callAs[server.Status](setup, p.client, "server.status")
	if err != nil {
		return false, err
	}
	hs, err := callAs[host.Status](setup, p.client, "host.status")
	if err != nil {
		return false, err
	}
	cancelSetup()
	f.online(p, st, &hs)

	heartbeat.Go(func() { f.heartbeat(sctx, cancel, p, stream, st.InstanceID) })
	for {
		ev, err := stream.Next(sctx)
		if err != nil {
			if cause := context.Cause(sctx); ctx.Err() == nil && cause != nil {
				err = cause
			}
			if errors.Is(err, io.EOF) {
				err = errors.New("the peer closed the connection")
			}
			return true, err
		}
		var hs *host.Status
		if strings.HasPrefix(ev.Topic, "host.") {
			cctx, cancelCall := context.WithTimeout(sctx, f.cfg.CallTimeout)
			if st, err := callAs[host.Status](cctx, p.client, "host.status"); err == nil {
				hs = &st
			}
			cancelCall()
		}
		f.event(p, ev, hs)
	}
}

// heartbeat pings p's event stream and calls its server.ping every
// Heartbeat, ending the session if either goes unanswered or p restarted.
func (f *manager) heartbeat(ctx context.Context, end context.CancelCauseFunc, p *peer, stream *client.Stream, instanceID string) {
	ticker := time.NewTicker(f.cfg.Heartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		cctx, cancel := context.WithTimeout(ctx, f.cfg.CallTimeout)
		err := stream.Ping(cctx)
		var pong server.Pong
		if err == nil {
			pong, err = callAs[server.Pong](cctx, p.client, "server.ping")
		}
		cancel()
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			end(fmt.Errorf("the peer stopped answering: %w", err))
			return
		case pong.InstanceID != instanceID:
			end(errors.New("the peer restarted"))
			return
		}
		// Seen, silently: a heartbeat isn't news.
		f.update(p, func(s *Snapshot) bool { now := time.Now().UTC(); s.LastSeen = &now; return false })
	}
}

// callAs calls method on c without params and decodes its result leniently,
// as a newer peer may add fields.
func callAs[T any](ctx context.Context, c *client.Client, method string) (T, error) {
	var v T
	raw, err := c.Call(ctx, method, nil)
	if err != nil {
		return v, err
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, fmt.Errorf("decoding the peer's %s: %w", method, err)
	}
	return v, nil
}

// online records p's hydrated state, publishing fleet.peer.restarted first
// if it's a new instance of a peer seen before.
func (f *manager) online(p *peer, st server.Status, hs *host.Status) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.peers[p.snap.Host] != p {
		return
	}
	s := &p.snap
	previous := s.InstanceID
	if s.Status != Online {
		f.log.Info("fleet: peer online", "host", s.Host, "instance_id", st.InstanceID)
	}
	now := time.Now().UTC()
	s.Status, s.LastError, s.LastSeen = Online, "", &now
	s.HostID, s.InstanceID, s.APIRevision, s.AtelierVersion = st.HostID, st.InstanceID, st.APIRevision, st.AtelierVersion
	s.Capabilities = slices.Clone(st.Capabilities)
	s.HostStatus = hs
	if previous != "" && previous != st.InstanceID {
		f.publishLocked(TopicRestarted, Restarted{Host: s.Host, PreviousInstanceID: previous, InstanceID: st.InstanceID})
	}
	f.publishLocked(TopicUpdated, *s)
}

// unreachable records why p couldn't be reached, publishing only when that
// changes, so a peer that stays away isn't news on every retry.
func (f *manager) unreachable(p *peer, err error) {
	msg := "unknown error"
	if err != nil {
		msg = err.Error()
	}
	f.update(p, func(s *Snapshot) bool {
		if s.Status == Unreachable && s.LastError == msg {
			return false
		}
		if s.Status == Online {
			f.log.Warn("fleet: lost a peer", "host", s.Host, "err", msg)
		}
		s.Status, s.LastError = Unreachable, msg
		return true
	})
}

// event records an event p sent, with p's host.status as it stands after
// it, if it was fetched. An op's log lines only refresh last_seen: they
// come too fast to be news.
func (f *manager) event(p *peer, ev rpc.Event, hs *host.Status) {
	quiet := ev.Topic == op.Topic && isLog(ev.Data)
	f.update(p, func(s *Snapshot) bool {
		now := time.Now().UTC()
		s.LastSeen = &now
		if quiet {
			return false
		}
		s.LastEvent = &Event{Topic: ev.Topic, Time: ev.Time, Data: ev.Data}
		if hs != nil {
			s.HostStatus = hs
		}
		return true
	})
}

// isLog reports whether an op.event's data is a log line.
func isLog(data json.RawMessage) bool {
	var ev struct {
		Kind op.EventKind `json:"kind"`
	}
	return json.Unmarshal(data, &ev) == nil && ev.Kind == op.EventLog
}

// clone copies s deeply, so the copy shares nothing with the cache.
func (s Snapshot) clone() Snapshot {
	s.Capabilities = slices.Clone(s.Capabilities)
	if s.LastSeen != nil {
		t := *s.LastSeen
		s.LastSeen = &t
	}
	if s.HostStatus != nil {
		hs := *s.HostStatus
		s.HostStatus = &hs
	}
	if s.LastEvent != nil {
		ev := *s.LastEvent
		ev.Data = bytes.Clone(ev.Data)
		s.LastEvent = &ev
	}
	return s
}

// snapshots returns copies of the cached snapshots of every peer, or of
// host only if it isn't empty, sorted by host. It never touches the network.
func (f *manager) snapshots(host string) ([]Snapshot, bool) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if host != "" {
		p, ok := f.peers[host]
		if !ok {
			return nil, false
		}
		return []Snapshot{p.snap.clone()}, true
	}
	snaps := make([]Snapshot, 0, len(f.peers))
	for _, p := range f.peers {
		snaps = append(snaps, p.snap.clone())
	}
	slices.SortFunc(snaps, func(a, b Snapshot) int { return strings.Compare(a.Host, b.Host) })
	return snaps, true
}

// call forwards method with params to host and returns its result, or the
// peer's error unchanged. It fails with not_found for a host that isn't
// followed and unavailable for one that isn't online.
func (f *manager) call(ctx context.Context, host, method string, params json.RawMessage) (json.RawMessage, error) {
	f.mu.RLock()
	p, ok := f.peers[host]
	var snap Snapshot
	if ok {
		snap = p.snap
	}
	f.mu.RUnlock()
	switch {
	case !ok:
		return nil, rpc.Errorf(rpc.CodeNotFound, "no peer %q in the fleet; see fleet.list", host).WithField("host")
	case snap.Status != Online:
		msg := fmt.Sprintf("peer %s is %s", host, snap.Status)
		if snap.LastError != "" {
			msg += ": " + snap.LastError
		}
		return nil, rpc.NewError(rpc.CodeUnavailable, msg)
	}
	return p.client.Call(ctx, method, params)
}
