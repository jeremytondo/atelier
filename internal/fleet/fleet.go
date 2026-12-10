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
	// TopicLocal carries this machine's own snapshot when it changes.
	TopicLocal = "fleet.local.updated"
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
	// heartbeat. It doesn't bound fleet.call, which the caller's context
	// does.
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

// manager follows a server's peers.
type manager struct {
	source  Source
	log     *slog.Logger
	publish func(topic string, data any) error
	// callLocal calls a method on this server, for the local snapshot; nil when
	// there's no local snapshot, as in tests of the peers alone.
	callLocal func(ctx context.Context, method string) (json.RawMessage, error)

	// discovered is set once the Source has answered.
	discovered atomic.Bool

	// mu guards peers and their snapshots. Changes publish their events
	// while holding it, so the events are in the order of the changes.
	mu    sync.RWMutex
	peers map[string]*peer
	// local is this machine's own snapshot, nil until it's first read.
	local *Snapshot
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
// srv shuts down, logging to srv's logger. fleet.*'s capability, fleet, is
// live once the Source has answered.
func Register(srv *server.Server, cfg Config) {
	if cfg.Source == nil {
		cfg.Source = tailscaleSource(tailscale.ReadStatus)
	}
	f := newManager(cfg.Source, srv.Publish, srv.Logger())
	f.callLocal = func(ctx context.Context, method string) (json.RawMessage, error) {
		return srv.Registry().Call(ctx, method, nil)
	}
	srv.AddCapability(capability, func(context.Context) bool { return f.discovered.Load() })
	f.register(srv.Registry())
	srv.Go(f.run)
	srv.Go(f.runLocal)
}

// newManager returns a manager that follows the peers source finds,
// publishes its events with publish and logs to log. run starts it.
func newManager(source Source, publish func(topic string, data any) error, log *slog.Logger) *manager {
	return &manager{source: source, log: log, publish: publish, peers: map[string]*peer{}}
}

// run discovers peers every interval and follows them until ctx is done,
// then waits for the peers' connections to close.
func (f *manager) run(ctx context.Context) {
	defer f.followers.Wait()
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
				if err := f.publish(TopicReady, struct{}{}); err != nil {
					f.log.Warn("fleet: publishing an event", "topic", TopicReady, "err", err)
				}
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
	services := servicesOf(setup, st, func(ctx context.Context) (serviceapi.List, error) {
		return callAs[serviceapi.List](ctx, p.client, "service.list")
	})
	cancelSetup()
	f.online(p, st, &hs, services)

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
		if ev.Topic == serviceapi.TopicVersions {
			var v serviceapi.VersionsEvent
			if json.Unmarshal(ev.Data, &v) == nil && v.Services != nil {
				f.update(p, func(s *Snapshot) bool {
					s.Services = v.Services
					return false // the event, recorded next, publishes it
				})
			}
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
		// Versions missed while hydrating are asked for again.
		var services []serviceapi.ServiceVersions
		if err == nil && f.missingServices(p) {
			services = servicesOf(cctx, st, func(ctx context.Context) (serviceapi.List, error) {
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
			changed := false
			if services != nil {
				s.Services, changed = services, true
			}
			dirty := dirtyOf(st)
			if !changed && s.APIRevision == st.APIRevision && slices.Equal(s.Capabilities, st.Capabilities) &&
				s.AtelierVersion == st.AtelierVersion && s.Commit == st.Commit && sameBoolPtr(s.Dirty, dirty) {
				return false // seen, silently: a heartbeat isn't news
			}
			s.APIRevision, s.Capabilities, s.AtelierVersion = st.APIRevision, slices.Clone(st.Capabilities), st.AtelierVersion
			s.Commit, s.Dirty = st.Commit, dirty
			return true
		})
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

// missingServices reports whether p has no services' versions yet.
func (f *manager) missingServices(p *peer) bool {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return p.snap.Services == nil
}

// versionsRevision is the first API revision whose service.list carries
// versions.
const versionsRevision = 3

// servicesOf lists a server's services' versions with list, when its
// server.status says it serves service.* with versions; nil when it
// doesn't, as an older server, or the list fails.
func servicesOf(ctx context.Context, st server.Status, list func(context.Context) (serviceapi.List, error)) []serviceapi.ServiceVersions {
	if st.APIRevision < versionsRevision || !slices.Contains(st.Capabilities, "systemd") && !slices.Contains(st.Capabilities, "launchd") {
		return nil
	}
	l, err := list(ctx)
	if err != nil || len(l.Services) == 0 {
		return nil
	}
	versions := serviceapi.VersionsOf(l)
	if slices.ContainsFunc(versions, func(v serviceapi.ServiceVersions) bool { return v.Versions.Channel == "" }) {
		return nil // an older server, which reads no versions
	}
	return versions
}

// online records p's hydrated state, publishing fleet.peer.restarted first
// if it's a new instance of a peer seen before.
func (f *manager) online(p *peer, st server.Status, hs *host.Status, services []serviceapi.ServiceVersions) {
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
	data := ev.Data
	if len(data) > maxEventData {
		data = fmt.Appendf(nil, `{"truncated":true,"bytes":%d}`, len(data))
	}
	f.update(p, func(s *Snapshot) bool {
		now := time.Now().UTC()
		s.LastSeen = &now
		s.LastEvent = &Event{Topic: ev.Topic, Time: ev.Time, Data: data}
		if hs != nil {
			s.HostStatus = hs
		}
		return true
	})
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
	s.Services = cloneServices(s.Services)
	if s.LastEvent != nil {
		ev := *s.LastEvent
		ev.Data = bytes.Clone(ev.Data)
		s.LastEvent = &ev
	}
	return s
}

func cloneServices(list []serviceapi.ServiceVersions) []serviceapi.ServiceVersions {
	if list == nil {
		return nil
	}
	out := slices.Clone(list)
	for i := range out {
		v := &out[i].Versions
		if v.NeedsRestart != nil {
			v.NeedsRestart = new(*v.NeedsRestart)
		}
		if v.Behind != nil {
			v.Behind = new(*v.Behind)
		}
		if out[i].Verdict != nil {
			verdict := *out[i].Verdict
			out[i].Verdict = &verdict
		}
	}
	return out
}

// runLocal keeps this machine's own snapshot, read from this server, as a
// peer's is: its server.status, host.status and service.list, every
// heartbeat, publishing fleet.local.updated when it changes.
func (f *manager) runLocal(ctx context.Context) {
	if f.callLocal == nil {
		return
	}
	ticker := time.NewTicker(heartbeat)
	defer ticker.Stop()
	for {
		f.refreshLocal(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// refreshLocal reads this machine's snapshot. What it can't read now keeps
// what was read before.
func (f *manager) refreshLocal(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	call := func(method string, v any) bool {
		raw, err := f.callLocal(ctx, method)
		return err == nil && json.Unmarshal(raw, v) == nil
	}
	var st server.Status
	if !call("server.status", &st) {
		return
	}
	var hs host.Status
	hsOK := call("host.status", &hs)
	services := servicesOf(ctx, st, func(context.Context) (serviceapi.List, error) {
		var l serviceapi.List
		if !call("service.list", &l) {
			return l, errors.New("service.list failed")
		}
		return l, nil
	})
	f.mu.Lock()
	defer f.mu.Unlock()
	next := Snapshot{}
	if f.local != nil {
		next = f.local.clone()
	}
	if hsOK {
		next.HostStatus = &hs
	}
	if services != nil {
		next.Services = services
	}
	next.Host = localName(next.HostStatus)
	next.Endpoint = "local"
	next.Status = Online
	next.InstanceID, next.HostID, next.APIRevision = st.InstanceID, st.HostID, st.APIRevision
	next.AtelierVersion, next.Commit, next.Dirty = st.AtelierVersion, st.Commit, dirtyOf(st)
	next.Capabilities = slices.Clone(st.Capabilities)
	before := f.local
	now := time.Now().UTC()
	next.LastSeen = &now
	f.local = &next
	if before == nil || !sameIgnoringSeen(*before, next) {
		f.publishLocked(TopicLocal, next)
	}
}

// localName is this machine's short name, as peers know it: its MagicDNS
// name's first label, or else its hostname's.
func localName(hs *host.Status) string {
	if hs == nil {
		return ""
	}
	name := hs.Tailscale.DNSName
	if name == "" {
		name = hs.Hostname
	}
	short, _, _ := strings.Cut(name, ".")
	return short
}

func sameIgnoringSeen(a, b Snapshot) bool {
	a.LastSeen, b.LastSeen = nil, nil
	x, err1 := json.Marshal(a)
	y, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && bytes.Equal(x, y)
}

// localSnapshot returns a copy of this machine's snapshot, or nil before
// it's read.
func (f *manager) localSnapshot() *Snapshot {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.local == nil {
		return nil
	}
	s := f.local.clone()
	return &s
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
