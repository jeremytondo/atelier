// Package fleet serves fleet.*: this machine and the other Atelier servers
// on the tailnet, its peers, seen from this server.
//
// Register follows the peers a Source finds, Tailscale's by default, keeping
// one connection to each: it hydrates the peer's snapshot with
// server.status and host.status, then follows its events over /ws and folds
// them into an in-memory cache. This machine is a member too, flagged self:
// its snapshot is read from this server's own registry and kept current from
// the events this server publishes. fleet.list and fleet.status answer from
// that cache, without touching the network, and every change to it is
// published on the local bus as a fleet.peer.* event. fleet.call forwards
// any method to a peer, or runs it on this server for this machine, for
// local callers only.
package fleet

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/host"
	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/serviceapi"
	"github.com/jeremytondo/atelier/internal/socket"
)

// capability is fleet.*'s capability, live once the Source has answered.
const capability = "fleet"

// The topics of the events the fleet publishes.
const (
	TopicAdded     = "fleet.peer.added"
	TopicUpdated   = "fleet.peer.updated"
	TopicRemoved   = "fleet.peer.removed"
	TopicRestarted = "fleet.peer.restarted"
	// TopicReady is published once, when fleet.* goes live, so a client
	// that found it unavailable knows to ask again.
	TopicReady = "fleet.ready"
)

// topics are the topic filters followed on each peer. They never include
// fleet.*: two servers that follow each other would otherwise echo each
// other's fleet events forever. Nor op.log: an op's log lines are for those
// who ask the peer for them, not for every server in the fleet.
var topics = []string{"host.*", "op.event", "os.*", "mise.*", "service.*", "rex.*", "t3.*"}

// followed reports whether topic is one of topics, so an event a peer sends
// that wasn't asked for is dropped.
func followed(topic string) bool {
	for _, f := range topics {
		if prefix, ok := strings.CutSuffix(f, "*"); ok && strings.HasPrefix(topic, prefix) || f == topic {
			return true
		}
	}
	return false
}

// Timings, which tests lower.
var (
	// interval is how often the Source is asked.
	interval = 30 * time.Second
	// heartbeat is how often a connected peer is checked, to notice one
	// that vanished without closing its connection, or whose capabilities
	// changed.
	heartbeat = 30 * time.Second
	// callTimeout bounds discovering, connecting, hydrating and each
	// heartbeat, this machine's included. It doesn't bound fleet.call,
	// which the caller's context does.
	callTimeout = 10 * time.Second
	// minBackoff and maxBackoff bound the wait before reconnecting to a
	// peer, which doubles after each failure, with jitter.
	minBackoff = time.Second
	maxBackoff = time.Minute
)

// Bounds on what a peer may send.
const (
	// peerReadLimit bounds each response and event message read from a
	// peer.
	peerReadLimit = 1 << 20
	// maxEventData bounds the last event's data kept for a peer; a larger
	// one is kept as {"truncated": true, "bytes": N}.
	maxEventData = 16 << 10
)

// Peer is a server a Source found.
type Peer struct {
	// Host is the peer's short name, such as ws1, which fleet.* calls it by.
	Host string
	// DNSName is its MagicDNS name, if it has one.
	DNSName string
	// Target is how to reach it, as client.Resolve takes it: the http://
	// URL of its tailnet listener, or unix:///path in tests.
	Target string
}

// Source finds the peers to follow. It's polled every `interval`.
type Source func(ctx context.Context) ([]Peer, error)

// tailscaleSource finds the peers on the tailnet that read reports: the
// online Linux and macOS machines owned by the user who owns this one,
// reached at their tailnet listeners, on socket.TailnetPort.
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
		peers = append(peers, Peer{Host: name, DNSName: dns, Target: "http://" + dns + ":" + socket.TailnetPort})
	}
	return peers
}

// Config configures the fleet.
type Config struct {
	// Source finds the peers: the tailnet's, from tailscale status, by
	// default.
	Source Source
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
	Data  json.RawMessage `json:"data" doc:"The event's payload, as the peer sent it, or {\"truncated\": true, \"bytes\": N} if it was larger than 16 KiB."`
}

// Snapshot is what this server knows about a peer: its fleet.list entry,
// and more.
type Snapshot struct {
	ListEntry
	HostID         string       `json:"host_id,omitempty" doc:"The peer's stable host_id, once reached."`
	APIRevision    int          `json:"api_revision,omitempty" doc:"The API revision the peer speaks."`
	Capabilities   []string     `json:"capabilities,omitempty" doc:"The peer's capabilities, as its server.status lists them for this server."`
	AtelierVersion string       `json:"atelier_version,omitempty"`
	Commit         string       `json:"commit,omitempty" doc:"The peer's full Git commit SHA, once reached and when reported."`
	Dirty          *bool        `json:"dirty,omitempty" doc:"Whether the peer's binary was built from a working tree with uncommitted changes; present once reached on API revision 2 or newer."`
	HostStatus     *host.Status `json:"host_status,omitempty" doc:"The peer's host.status, refreshed on each host.* event it sends."`
	// Services are what the peer's service.list says of each service's
	// versions, refreshed by its service.versions events.
	Services  []serviceapi.ServiceVersions `json:"services,omitempty" doc:"Each managed service's versions and t3's verdict, as the peer's service.list reports them, refreshed on each service.versions event it sends; absent for a peer without them, such as an older one."`
	LastEvent *Event                       `json:"last_event,omitempty" doc:"The last event the peer sent."`
}

// Restarted is a fleet.peer.restarted event's data.
type Restarted struct {
	Host               string `json:"host"`
	PreviousInstanceID string `json:"previous_instance_id"`
	InstanceID         string `json:"instance_id"`
}

// manager follows a server's peers, and this machine.
type manager struct {
	source  Source
	log     *slog.Logger
	publish func(topic string, data any) error
	// local is this server, whose machine is the fleet's own member; nil
	// in tests of the peers alone, which have none.
	local *localServer

	// discovered is set once the Source has answered.
	discovered atomic.Bool

	// mu guards peers, self and their snapshots. Changes publish their
	// events while holding it, so the events are in the order of the
	// changes.
	mu    sync.RWMutex
	peers map[string]*peer
	// self is this machine's snapshot, nil until it's first read. Its host
	// never changes after.
	self *Snapshot
	// selfLive is set once self was published as fleet.peer.added, when
	// fleet.* went live; its changes are published only after.
	selfLive bool
	// retrySelfServices is set while this server's service.list failed in
	// a way that may pass, so the heartbeat asks again.
	retrySelfServices bool
	// refreshSelf asks for this server's server.status now, as when fleet.*
	// goes live and its capability with it.
	refreshSelf chan struct{}
	// followers are the peers' goroutines, and this machine's.
	followers sync.WaitGroup
}

// localServer is this server, as the fleet reads and follows it.
type localServer struct {
	// call calls a method on this server.
	call func(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, error)
	// watch follows the events this server publishes; see server.Watch.
	watch func(ctx context.Context, filters []string) (<-chan rpc.Event, error)
}

// peer is a peer being followed.
type peer struct {
	client *client.Client
	cancel context.CancelFunc
	target string
	snap   Snapshot
	// retryServices is set while the peer's service.list failed in a way
	// that may pass, so the heartbeat asks again; guarded by the manager's
	// mu.
	retryServices bool
}

// Register adds fleet.* to srv and follows the peers cfg.Source finds, until
// srv shuts down, logging to srv's logger. fleet.*'s capability, fleet, is
// live once the Source has answered.
func Register(srv *server.Server, cfg Config) {
	if cfg.Source == nil {
		cfg.Source = tailscaleSource(tailscale.ReadStatus)
	}
	f := newManager(cfg.Source, srv.Publish, srv.Logger())
	f.local = &localServer{call: srv.Registry().Call, watch: srv.Watch}
	srv.AddCapability(capability, func(context.Context) bool { return f.discovered.Load() })
	f.register(srv.Registry())
	srv.Go(f.run)
}

// newManager returns a manager that follows the peers source finds,
// publishes its events with publish and logs to log. run starts it.
func newManager(source Source, publish func(topic string, data any) error, log *slog.Logger) *manager {
	return &manager{source: source, log: log, publish: publish, peers: map[string]*peer{}, refreshSelf: make(chan struct{}, 1)}
}

// run follows this machine, then discovers peers every interval and follows
// them, until ctx is done, then waits for the peers' connections to close.
func (f *manager) run(ctx context.Context) {
	defer f.followers.Wait()
	if f.local != nil {
		// This machine is read first, so it's a member from the moment
		// fleet.* goes live.
		ready := make(chan struct{})
		f.followers.Go(func() { f.followSelf(ctx, ready) })
		select {
		case <-ready:
		case <-ctx.Done():
			return
		}
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var lastErr string
	for {
		dctx, cancel := context.WithTimeout(ctx, callTimeout)
		peers, err := f.source(dctx)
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
			if f.discovered.CompareAndSwap(false, true) {
				f.live()
			}
			f.sync(ctx, peers)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// live publishes fleet.ready, once fleet.* is live, then this machine as
// fleet.peer.added. It's never removed while the server runs.
func (f *manager) live() {
	f.mu.Lock()
	f.publishLocked(TopicReady, struct{}{})
	if f.self != nil {
		f.selfLive = true
		f.publishLocked(TopicAdded, *f.self)
	}
	f.mu.Unlock()
	// This server's server.status now lists fleet among its capabilities.
	select {
	case f.refreshSelf <- struct{}{}:
	default:
	}
}

// sync follows the peers found and stops following the ones gone. Only run
// calls it, so f.peers doesn't change between its reading and its locking.
func (f *manager) sync(ctx context.Context, found []Peer) {
	f.mu.RLock()
	self := ""
	if f.self != nil {
		self = f.self.Host
	}
	f.mu.RUnlock()
	want := map[string]Peer{}
	for _, p := range found {
		// This machine is never its own peer.
		if p.Host != "" && p.Host != self {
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
		rctx, cancel := context.WithTimeout(ctx, callTimeout)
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
	p := &peer{target: w.Target, snap: Snapshot{ListEntry: ListEntry{Host: w.Host, DNSName: w.DNSName, Endpoint: w.Target, Status: Connecting}}}
	target, err := r.target, r.err
	if err != nil {
		// A target that can't resolve won't later; there's nothing to retry.
		p.snap.Status, p.snap.LastError = Unreachable, err.Error()
		f.peers[w.Host] = p
		f.publishLocked(TopicAdded, p.snap)
		return
	}
	p.client = client.New(target)
	p.client.SetReadLimit(peerReadLimit)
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
	backoff := minBackoff
	for {
		hydrated, err := f.session(ctx, p)
		if ctx.Err() != nil {
			return
		}
		if hydrated {
			backoff = minBackoff
		}
		f.unreachable(p, err)
		// Wait between half the backoff and all of it, so peers that went
		// away together don't all come back at once.
		wait := backoff/2 + rand.N(backoff/2+1)
		backoff = min(backoff*2, maxBackoff)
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
	var beating sync.WaitGroup
	defer beating.Wait()
	defer cancel(nil)

	// Subscribe before hydrating, so no event between the two is missed.
	setup, cancelSetup := context.WithTimeout(sctx, callTimeout)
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
	// A peer without service.* or its versions, as an older one, still
	// comes online.
	services, retry := servicesOf(setup, st, func(ctx context.Context) (serviceapi.List, error) {
		return callAs[serviceapi.List](ctx, p.client, "service.list")
	})
	cancelSetup()
	f.online(p, st, &hs, services, retry)

	beating.Go(func() { f.heartbeat(sctx, cancel, p, stream, st.InstanceID) })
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
		if !followed(ev.Topic) {
			continue
		}
		var hs *host.Status
		if strings.HasPrefix(ev.Topic, "host.") {
			cctx, cancelCall := context.WithTimeout(sctx, callTimeout)
			if st, err := callAs[host.Status](cctx, p.client, "host.status"); err == nil {
				hs = &st
			}
			cancelCall()
		}
		f.event(p, ev, hs)
	}
}

// heartbeat pings p's event stream and calls its server.status every
// heartbeat, ending the session if either goes unanswered or p restarted,
// and publishing the peer's snapshot if its API revision or capabilities
// changed.
func (f *manager) heartbeat(ctx context.Context, end context.CancelCauseFunc, p *peer, stream *client.Stream, instanceID string) {
	ticker := time.NewTicker(heartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		cctx, cancel := context.WithTimeout(ctx, callTimeout)
		err := stream.Ping(cctx)
		var st server.Status
		if err == nil {
			st, err = callAs[server.Status](cctx, p.client, "server.status")
		}
		// Versions missed while hydrating, as the list failed in a way that
		// may pass, are asked for again.
		var services []serviceapi.ServiceVersions
		asked, retry := false, false
		if err == nil && f.retryingServices(p) {
			asked = true
			services, retry = servicesOf(cctx, st, func(ctx context.Context) (serviceapi.List, error) {
				return callAs[serviceapi.List](ctx, p.client, "service.list")
			})
		}
		cancel()
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			end(fmt.Errorf("the peer stopped answering: %w", err))
			return
		case st.InstanceID != instanceID:
			end(errors.New("the peer restarted"))
			return
		}
		f.update(p, func(s *Snapshot) bool {
			now := time.Now().UTC()
			s.LastSeen = &now
			if asked {
				p.retryServices = retry
			}
			// Seen, silently, if nothing changed: a heartbeat isn't news.
			return refreshed(s, st, services)
		})
	}
}

// refreshed records in s what a heartbeat's server.status says, st, and
// services if s has none, reporting whether that changed anything: its API
// revision, capabilities or build metadata.
func refreshed(s *Snapshot, st server.Status, services []serviceapi.ServiceVersions) bool {
	changed := false
	// A service.versions event that came meanwhile is newer.
	if services != nil && s.Services == nil {
		s.Services, changed = services, true
	}
	dirty := dirtyOf(st)
	if !changed && s.APIRevision == st.APIRevision && slices.Equal(s.Capabilities, st.Capabilities) &&
		s.AtelierVersion == st.AtelierVersion && s.Commit == st.Commit && sameBoolPtr(s.Dirty, dirty) {
		return false
	}
	s.APIRevision, s.Capabilities, s.AtelierVersion = st.APIRevision, slices.Clone(st.Capabilities), st.AtelierVersion
	s.Commit, s.Dirty = st.Commit, dirty
	return true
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

// retryingServices reports whether p's services' versions should be asked
// for again: it has none, and its service.list failed in a way that may
// pass.
func (f *manager) retryingServices(p *peer) bool {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return p.retryServices && p.snap.Services == nil
}

// versionsRevision is the first API revision whose service.list carries
// versions.
const versionsRevision = 3

// servicesOf lists a server's services' versions with list, when its
// server.status says its service.list carries them; nil when it doesn't, as
// an older server, or the list fails or is empty. It reports whether to
// try again: only when the list failed in a way that may pass, not when
// service.* isn't supported, or the server refused or doesn't know it.
func servicesOf(ctx context.Context, st server.Status, list func(context.Context) (serviceapi.List, error)) (services []serviceapi.ServiceVersions, retry bool) {
	if st.APIRevision < versionsRevision {
		return nil, false
	}
	l, err := list(ctx)
	if err != nil {
		switch rpc.AsError(err).Data.Code {
		case rpc.CodeNotSupported, rpc.CodeNotFound, rpc.CodeRefused, rpc.CodeBadRequest:
			return nil, false
		}
		return nil, true
	}
	if len(l.Services) == 0 {
		return nil, false
	}
	return serviceapi.VersionsOf(l), false
}

// online records p's hydrated state, publishing fleet.peer.restarted first
// if it's a new instance of a peer seen before.
func (f *manager) online(p *peer, st server.Status, hs *host.Status, services []serviceapi.ServiceVersions, retryServices bool) {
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
	s.Commit, s.Dirty = st.Commit, dirtyOf(st)
	s.Capabilities = slices.Clone(st.Capabilities)
	s.HostStatus = hs
	s.Services = services
	p.retryServices = retryServices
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
// it, if it was fetched. Data larger than maxEventData is kept as a marker
// saying how large it was.
func (f *manager) event(p *peer, ev rpc.Event, hs *host.Status) {
	f.update(p, eventChange(ev, hs))
}

// eventChange is the change an event makes to a member's snapshot: it's
// the last event, and it brings host.status, hs, if that was fetched after
// it, and the services' versions, if it's service.versions.
func eventChange(ev rpc.Event, hs *host.Status) func(s *Snapshot) bool {
	data := ev.Data
	if len(data) > maxEventData {
		data = fmt.Appendf(nil, `{"truncated":true,"bytes":%d}`, len(data))
	}
	var services []serviceapi.ServiceVersions
	if ev.Topic == serviceapi.TopicVersions {
		var v serviceapi.VersionsEvent
		if json.Unmarshal(ev.Data, &v) == nil {
			services = v.Services
		}
	}
	return func(s *Snapshot) bool {
		now := time.Now().UTC()
		s.LastSeen = &now
		s.LastEvent = &Event{Topic: ev.Topic, Time: ev.Time, Data: data}
		if hs != nil {
			s.HostStatus = hs
		}
		if services != nil {
			s.Services = services
		}
		return true
	}
}

// dirtyOf returns a pointer to st.Dirty for peers speaking API revision 2 or
// newer, and nil for older peers that do not report dirty state.
func dirtyOf(st server.Status) *bool {
	if st.APIRevision < 2 {
		return nil
	}
	return new(st.Dirty)
}

func sameBoolPtr(a, b *bool) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// clone copies s deeply, so the copy shares nothing with the cache.
func (s Snapshot) clone() Snapshot {
	s.Capabilities = slices.Clone(s.Capabilities)
	if s.Dirty != nil {
		d := *s.Dirty
		s.Dirty = &d
	}
	if s.LastSeen != nil {
		t := *s.LastSeen
		s.LastSeen = &t
	}
	if s.HostStatus != nil {
		hs := *s.HostStatus
		s.HostStatus = &hs
	}
	// The services' pointers are never written through, only replaced.
	s.Services = slices.Clone(s.Services)
	if s.LastEvent != nil {
		ev := *s.LastEvent
		ev.Data = bytes.Clone(ev.Data)
		s.LastEvent = &ev
	}
	return s
}

// followSelf keeps this machine's snapshot current until ctx is done, as a
// peer's is: it watches this server's events, reads its server.status,
// host.status and service.list, then folds in each event published on
// topics, re-reading host.status after a host.* event, and checks
// server.status every heartbeat. It closes ready once the snapshot was
// first read. A watch that falls behind is started again, and the snapshot
// read again.
func (f *manager) followSelf(ctx context.Context, ready chan<- struct{}) {
	readOnce := sync.OnceFunc(func() { close(ready) })
	defer readOnce()
	ticker := time.NewTicker(heartbeat)
	defer ticker.Stop()
	for ctx.Err() == nil {
		wctx, cancel := context.WithCancel(ctx)
		// Watch before reading, so no event between the two is missed.
		events, err := f.local.watch(wctx, topics)
		if err != nil {
			// The topics are valid, so this can't happen.
			cancel()
			f.log.Error("fleet: can't follow this machine's events", "err", err)
			return
		}
		f.readSelf(ctx)
		readOnce()
		f.followSelfEvents(ctx, events, ticker.C)
		cancel()
	}
}

// followSelfEvents folds this server's events into this machine's snapshot
// until ctx is done or the watch ends, and refreshes its server.status on
// each tick and when asked.
func (f *manager) followSelfEvents(ctx context.Context, events <-chan rpc.Event, tick <-chan time.Time) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-events:
			if !ok {
				if ctx.Err() == nil {
					f.log.Warn("fleet: fell behind this machine's events; reading it again")
				}
				return
			}
			if !followed(ev.Topic) {
				continue
			}
			var hs *host.Status
			if strings.HasPrefix(ev.Topic, "host.") {
				cctx, cancel := context.WithTimeout(ctx, callTimeout)
				if st, err := localAs[host.Status](cctx, f.local, "host.status"); err == nil {
					hs = &st
				}
				cancel()
			}
			f.updateSelf(eventChange(ev, hs))
		case <-tick:
			f.refreshSelfStatus(ctx)
		case <-f.refreshSelf:
			f.refreshSelfStatus(ctx)
		}
	}
}

// readSelf reads this machine's snapshot from this server, as a peer's is
// hydrated: its server.status, host.status and service.list. What fails is
// left as it was. The first read names the member: its MagicDNS name's
// first label, else its hostname's.
func (f *manager) readSelf(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	st, stErr := localAs[server.Status](ctx, f.local, "server.status")
	var hs *host.Status
	var services []serviceapi.ServiceVersions
	var retry bool
	// host.status and service.list may each take a while; neither waits
	// for the other.
	var wg sync.WaitGroup
	wg.Go(func() {
		if v, err := localAs[host.Status](ctx, f.local, "host.status"); err == nil {
			hs = &v
		}
	})
	if stErr == nil {
		wg.Go(func() {
			services, retry = servicesOf(ctx, st, func(ctx context.Context) (serviceapi.List, error) {
				return localAs[serviceapi.List](ctx, f.local, "service.list")
			})
		})
	}
	wg.Wait()
	if stErr != nil {
		f.log.Warn("fleet: can't read this server's server.status", "err", stErr)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.self
	if s == nil {
		s = &Snapshot{ListEntry: ListEntry{Host: localName(hs), Endpoint: "local", Status: Online, Self: true}}
		f.self = s
	}
	if hs != nil {
		s.DNSName, s.HostStatus = hs.Tailscale.DNSName, hs
	}
	if stErr == nil {
		s.HostID, s.InstanceID = st.HostID, st.InstanceID
		refreshed(s, st, nil)
		s.Services, f.retrySelfServices = services, retry
	}
	now := time.Now().UTC()
	s.LastSeen = &now
	if f.selfLive {
		f.publishLocked(TopicUpdated, *s)
	}
}

// refreshSelfStatus is this machine's heartbeat: it reads this server's
// server.status, and its service.list again while that failed in a way
// that may pass, and publishes the snapshot if they changed it.
func (f *manager) refreshSelfStatus(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	st, err := localAs[server.Status](ctx, f.local, "server.status")
	if err != nil {
		return
	}
	f.mu.RLock()
	asked := f.retrySelfServices && f.self != nil && f.self.Services == nil
	f.mu.RUnlock()
	var services []serviceapi.ServiceVersions
	retry := false
	if asked {
		services, retry = servicesOf(ctx, st, func(ctx context.Context) (serviceapi.List, error) {
			return localAs[serviceapi.List](ctx, f.local, "service.list")
		})
	}
	f.updateSelf(func(s *Snapshot) bool {
		if asked {
			f.retrySelfServices = retry
		}
		// Unknown only if the first read's server.status failed.
		identified := s.InstanceID == ""
		s.HostID, s.InstanceID = st.HostID, st.InstanceID
		return refreshed(s, st, services) || identified
	})
}

// updateSelf changes this machine's snapshot with change, and if change
// reports it changed something, marks when and publishes
// fleet.peer.updated, once fleet.* is live.
func (f *manager) updateSelf(change func(s *Snapshot) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.self == nil || !change(f.self) {
		return
	}
	now := time.Now().UTC()
	f.self.LastSeen = &now
	if f.selfLive {
		f.publishLocked(TopicUpdated, *f.self)
	}
}

// localAs calls method on this server without params and decodes its
// result.
func localAs[T any](ctx context.Context, l *localServer, method string) (T, error) {
	var v T
	raw, err := l.call(ctx, method, nil)
	if err != nil {
		return v, err
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, fmt.Errorf("decoding this server's %s: %w", method, err)
	}
	return v, nil
}

// localName is this machine's short name, as peers know it: its MagicDNS
// name's first label, else its hostname's, as host.status reports them, or
// else the OS's hostname, so the member always has one.
func localName(hs *host.Status) string {
	name := ""
	if hs != nil {
		name = cmp.Or(hs.Tailscale.DNSName, hs.Hostname)
	}
	if name == "" {
		name, _ = os.Hostname()
	}
	short, _, _ := strings.Cut(name, ".")
	return cmp.Or(short, "localhost")
}

// snapshots returns copies of the cached snapshots of every member, this
// machine and its peers, or of host only if it isn't empty, sorted by host.
// It never touches the network.
func (f *manager) snapshots(host string) ([]Snapshot, bool) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if host != "" {
		if f.self != nil && f.self.Host == host {
			return []Snapshot{f.self.clone()}, true
		}
		p, ok := f.peers[host]
		if !ok {
			return nil, false
		}
		return []Snapshot{p.snap.clone()}, true
	}
	snaps := make([]Snapshot, 0, len(f.peers)+1)
	if f.self != nil {
		snaps = append(snaps, f.self.clone())
	}
	for _, p := range f.peers {
		snaps = append(snaps, p.snap.clone())
	}
	slices.SortFunc(snaps, func(a, b Snapshot) int { return strings.Compare(a.Host, b.Host) })
	return snaps, true
}

// call forwards method with params to host and returns its result, or the
// peer's error unchanged. For this machine, it runs method on this server,
// with the caller's ctx, as a call on server.sock would. It fails with
// not_found for a host that isn't a member and unavailable for one that
// isn't online.
func (f *manager) call(ctx context.Context, host, method string, params json.RawMessage) (json.RawMessage, error) {
	f.mu.RLock()
	self := f.self != nil && f.self.Host == host
	p, ok := f.peers[host]
	var snap Snapshot
	if ok {
		snap = p.snap
	}
	f.mu.RUnlock()
	if self {
		return f.local.call(ctx, method, params)
	}
	switch {
	case !ok:
		return nil, rpc.Errorf(rpc.CodeNotFound, "no member %q in the fleet; see fleet.list", host).WithField("host")
	case snap.Status != Online:
		msg := fmt.Sprintf("peer %s is %s", host, snap.Status)
		if snap.LastError != "" {
			msg += ": " + snap.LastError
		}
		return nil, rpc.NewError(rpc.CodeUnavailable, msg)
	}
	return p.client.Call(ctx, method, params)
}
