// Package fleet serves host.list and its events for this machine and the other Atelier servers
// on the tailnet, its peers, seen from this server.
//
// Register follows the peers a Source finds, Tailscale's by default, keeping
// one connection to each: it hydrates the peer's snapshot with
// server.status and host.status, then follows its events over /ws and folds
// them into an in-memory cache. This machine is a member too, flagged self:
// its snapshot is read from this server's own registry and kept current from
// the events this server publishes. host.list answers from
// that cache, without touching the network, and every change to it is
// published on the local bus as a host.list.* event. host.call forwards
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
	"net"
	"net/netip"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/host"
	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/serviceapi"
	"github.com/jeremytondo/atelier/internal/socket"
	"github.com/jeremytondo/atelier/internal/transfer"
)

// capability is host.list.*'s capability, live once the Source has answered.
const capability = "fleet"

// The topics of the events the fleet publishes.
const (
	TopicAdded     = "host.list.added"
	TopicUpdated   = "host.list.updated"
	TopicRemoved   = "host.list.removed"
	TopicRestarted = "host.list.restarted"
	// TopicReady is published once, when host.list.* goes live, so a client
	// that found it unavailable knows to ask again.
	TopicReady = "host.list.ready"
)

// topics are the topic filters followed on each peer. They never include
// host.list.*: two servers that follow each other would otherwise echo each
// other's fleet events forever. Nor job.log: a job's log lines are for those
// who ask the peer for them, not for every server in the fleet.
var topics = []string{"host.changed", "job.event", "os.*", "tools.*", "service.*", "rex.*", "t3.*"}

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
	// heartbeat, this machine's included. For host.call it bounds only
	// discovery. The forwarded method keeps the caller's deadline.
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
	// Host is the peer's short name, such as ws1, which host.list.* calls it by.
	Host string
	// DNSName is its MagicDNS name, if it has one.
	DNSName string
	// Target is how to reach it, as client.Resolve takes it: the http://
	// URL of its tailnet listener, or unix:///path in tests.
	Target string
	// Self marks this machine's own entry, never followed: a Source may
	// list it to say what its peers call it, by Host and DNSName.
	Self      bool
	NodeID    string
	Offline   bool
	ambiguous bool
}

// Source finds the peers to follow, and may list this machine too, marked
// Self. It's polled every `interval`.
type Source func(ctx context.Context) ([]Peer, error)

// tailscaleSource finds the peers on the tailnet that read reports: the
// known Linux and macOS machines owned by the user who owns this one,
// reached at their tailnet listeners, on socket.TailnetPort; and this
// machine, by the MagicDNS name they know it by.
func tailscaleSource(read func(context.Context) (tailscale.Status, error)) Source {
	return policySource(read, func() server.FleetPolicy { return server.FleetPolicy{} })
}

func policySource(read func(context.Context) (tailscale.Status, error), policy func() server.FleetPolicy) Source {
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
		peers := peersOf(st)
		cfg := policy()
		if cfg.Manage && st.Self.ID != "" && st.Self.ID != cfg.VMNode {
			for _, n := range st.Peer {
				if n == nil || n.ShareeNode || !cfg.IsVM(n.ID, n.Tags) || n.OS != "linux" || len(n.TailscaleIPs) == 0 {
					continue
				}
				dns := strings.TrimSuffix(n.DNSName, ".")
				name, _, _ := strings.Cut(dns, ".")
				ip, err := netip.ParseAddr(n.TailscaleIPs[0])
				if name == "" || err != nil {
					continue
				}
				peers = append(peers, Peer{Host: name, DNSName: dns, NodeID: n.ID, Offline: !n.Online, Target: "http://" + net.JoinHostPort(ip.String(), socket.TailnetPort)})
			}
		}
		if st.Self != nil {
			dns := strings.TrimSuffix(st.Self.DNSName, ".")
			if name, _, _ := strings.Cut(dns, "."); name != "" {
				peers = append(peers, Peer{Host: name, DNSName: dns, Self: true, NodeID: st.Self.ID})
			}
		}
		return peers, nil
	}
}

func peersOf(st tailscale.Status) []Peer {
	peers := []Peer{}
	for _, n := range st.OwnedPeers() {
		if n.OS != "linux" && n.OS != "macOS" || n.ID != "" && n.ID == st.Self.ID {
			continue
		}
		dns := strings.TrimSuffix(n.DNSName, ".")
		name, _, _ := strings.Cut(dns, ".")
		if name == "" {
			continue
		}
		p := Peer{Host: name, DNSName: dns, NodeID: n.ID, Offline: !n.Online, Target: "http://" + dns + ":" + socket.TailnetPort}
		if n.ID == "" {
			p.ambiguous = true
		}
		peers = append(peers, p)
	}
	return peers
}

// Config configures the fleet.
type Config struct {
	// Home defaults to the current user’s home. Tests isolate each host.
	Home string
	// Source finds the peers: the tailnet's, from tailscale status, by
	// default.
	Source Source
}

// State is a peer's connection state.
type State string

const (
	// Connecting: found, and not yet reached.
	Connecting State = "connecting"
	Offline    State = "offline"
	Unknown    State = "unknown"
	Ambiguous  State = "ambiguous"
	// Online: connected, its snapshot hydrated and its events followed.
	Online State = "online"
	// Unreachable: the last attempt to reach it failed; last_error says
	// why. It's retried with backoff.
	Unreachable State = "unreachable"
)

// Event is the last event a peer sent.
type Event struct {
	Topic string          `json:"topic" doc:"The event's topic on the peer, such as job.event."`
	Time  time.Time       `json:"time" doc:"When the peer published it."`
	Data  json.RawMessage `json:"data" doc:"The event's payload, as the peer sent it, or {\"truncated\": true, \"bytes\": N} if it was larger than 16 KiB."`
}

// Snapshot is what this server knows about a peer: its host.list entry,
// and more.
type Snapshot struct {
	ListEntry

	Compatibility  string       `json:"compatibility,omitempty"`
	APIMinRevision int          `json:"api_min_revision,omitempty"`
	APIRevision    int          `json:"api_revision,omitempty" doc:"The API revision the peer speaks."`
	Capabilities   []string     `json:"capabilities,omitempty" doc:"The peer's capabilities, as its server.status lists them for this server."`
	AtelierVersion string       `json:"atelier_version,omitempty"`
	Commit         string       `json:"commit,omitempty" doc:"The peer's full Git commit SHA, once reached and when reported."`
	Dirty          *bool        `json:"dirty,omitempty" doc:"Whether the peer's binary was built from a working tree with uncommitted changes; present once reached on API revision 2 or newer."`
	HostStatus     *host.Status `json:"host_status,omitempty" doc:"The peer's host.status, refreshed on each host.changed event it sends."`
	// Services are what the peer's service.list says of each service's
	// versions, refreshed by its service.versions events.
	Services  []serviceapi.ServiceVersions `json:"services,omitempty" doc:"Each managed service's versions and t3's verdict, as the peer's service.list reports them, refreshed on each service.versions event it sends; absent for a peer without them, such as an older one."`
	LastEvent *Event                       `json:"last_event,omitempty" doc:"The last event the peer sent."`
}

// Restarted is a host.list.restarted event's data.
type Restarted struct {
	Host               string `json:"host"`
	PreviousInstanceID string `json:"previous_instance_id"`
	InstanceID         string `json:"instance_id"`
}

// manager follows a server's peers, and this machine.
type manager struct {
	network transfer.Network
	socket  string
	jobs    *job.Engine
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
	// discoveryStale also covers requested names absent from the cache.
	discoveryStale bool
	// self is this machine's snapshot, nil until it's first read, after
	// host.list.* went live. It's listed only while selfShownLocked.
	self *Snapshot
	// selfName is what the Source last said this machine is called, by
	// its entry marked Self; empty when it said nothing.
	selfName Peer

	// retrySelfServices is set while this server's service.list failed in
	// a way that may pass, so the heartbeat asks again if no services are
	// known.
	retrySelfServices bool
	// followers are the peers' goroutines, and this machine's.
	followers sync.WaitGroup
	previews  previewStore
}

// caller calls a method on a server: a peer's client.Call, or this
// server's registry's Call.
type caller func(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, error)

// localServer is this server, as the fleet reads and follows it.
type localServer struct {
	hostname string
	call     caller
	// watch follows the events this server publishes; see server.Watch.
	watch func(ctx context.Context, filters []string) <-chan rpc.Event
}

// peer is a peer being followed.
type peer struct {
	client *client.Client
	cancel context.CancelFunc
	target string
	source Peer
	snap   Snapshot
	// retryServices is set while the peer's service.list failed in a way
	// that may pass, so the heartbeat asks again; guarded by the manager's
	// mu.
	retryServices bool
}

// Register adds host.list.* to srv and follows the peers cfg.Source finds, until
// srv shuts down, logging to srv's logger. host.list.*'s capability, fleet, is
// live once the Source has answered.
func Register(srv *server.Server, cfg Config) {
	if cfg.Source == nil {
		cfg.Source = policySource(tailscale.ReadStatus, srv.Policy)
	}
	f := newManager(cfg.Source, srv.Publish, srv.Logger())
	f.jobs = srv.Jobs()
	if cfg.Home == "" {
		cfg.Home, _ = os.UserHomeDir()
	}
	f.network = srv.EnableTransfers(cfg.Home)
	f.socket = srv.Listeners()[0].Path
	f.local = &localServer{hostname: srv.Hostname(), call: srv.Registry().Call, watch: srv.Watch}
	srv.AddCapability(capability, func(context.Context) bool { return f.discovered.Load() })
	f.register(srv.Registry())
	srv.Go(f.run)
}

// newManager returns a manager that follows the peers source finds,
// publishes its events with publish and logs to log. run starts it.
func newManager(source Source, publish func(topic string, data any) error, log *slog.Logger) *manager {
	return &manager{source: source, log: log, publish: publish, peers: map[string]*peer{}}
}

// run discovers peers every interval and follows them, and this machine
// once host.list.* is live, until ctx is done, then waits for the peers'
// connections, and this machine's watch, to close.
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
			f.mu.Lock()
			f.discoveryStale = true
			for _, p := range f.peers {
				if !p.snap.Stale {
					p.snap.Stale = true
					f.publishLocked(TopicUpdated, p.snap)
				}
			}
			f.mu.Unlock()
		default:
			lastErr = ""
			first := !f.discovered.Load()
			f.sync(ctx, peers)
			if first && f.local != nil {
				f.followers.Go(func() { f.followSelf(ctx) })
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Normalize the entire discovery result, including aliases outside a
// requested subset. Polls, reconnects and live checks must agree on which
// names and node identities are unambiguous.
func normalize(found []Peer) (Peer, map[string]Peer) {
	var self Peer
	want := map[string]Peer{}
	nodeCounts := map[string]int{}
	for _, p := range found {
		if p.NodeID != "" {
			nodeCounts[p.NodeID]++
		}
	}
	for _, p := range found {
		if nodeCounts[p.NodeID] > 1 {
			p.ambiguous = true
		}
		switch {
		case p.Self:
			p.ambiguous = p.ambiguous || self.Self
			self = p
		case p.Host != "":
			if p.Host == All || p.Host == Self {
				p.Host = "@" + p.Host
				p.ambiguous = true
			}
			if _, exists := want[p.Host]; exists {
				p = Peer{Host: p.Host, ambiguous: true}
			}
			want[p.Host] = p
		}
	}
	// This machine is never its own peer. Only the Source's entry for it
	// excludes one: a peer that just has its hostname stays.
	if _, clash := want[self.Host]; clash {
		want[self.Host] = Peer{Host: self.Host, ambiguous: true}
	}
	return self, want
}

// binding verifies that a live endpoint still belongs to this discovery
// entry. It never mutates the cache or holds the cache lock during I/O.
func (f *manager) binding(ctx context.Context, m ListEntry) string {
	found, err := f.source(ctx)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "timeout"
		}
		return "discovery_stale"
	}
	self, peers := normalize(found)
	p, ok := peers[m.Host]
	if m.Self {
		if ok || self.ambiguous || m.NodeID == "" || self.NodeID != m.NodeID || self.Host != m.Host || self.DNSName != m.DNSName {
			return "membership_changed"
		}
		return ""
	}
	if !ok || p.ambiguous || p.NodeID != m.NodeID || p.Target != m.Endpoint || p.DNSName != m.DNSName {
		return "membership_changed"
	}
	if p.Offline {
		return "offline"
	}
	return ""
}

// sync follows the peers found and stops following the ones gone, and
// names this machine as the Source's entry marked Self does. Only run calls
// it, and only it adds or removes peers, so f.peers doesn't change between
// its reading and its locking.
func (f *manager) sync(ctx context.Context, found []Peer) {
	self, want := normalize(found)
	// Resolve the new peers' targets before locking, so reads of the cache
	// never wait on it.
	resolved := map[string]resolution{}
	f.mu.RLock()
	for name, w := range want {
		if p, ok := f.peers[name]; !ok || p.source != w {
			resolved[name] = resolution{}
		}
	}
	f.mu.RUnlock()
	for name := range resolved {
		rctx, cancel := context.WithTimeout(ctx, callTimeout)
		var target client.Target
		var err error
		if want[name].Target == "" {
			err = errors.New("missing peer endpoint")
		} else if !want[name].Offline && !want[name].ambiguous {
			target, err = client.Resolve(rctx, want[name].Target)
		}
		cancel()
		resolved[name] = resolution{target, err}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.discoveryStale = false
	if f.discovered.CompareAndSwap(false, true) {
		f.publishLocked(TopicReady, struct{}{})
	}
	shown := f.selfShownLocked()
	f.selfName = self
	if f.local != nil && f.self == nil {
		f.self = &Snapshot{ListEntry: ListEntry{Self: true, Host: localName(&host.Status{Hostname: f.local.hostname}), Endpoint: "local", Status: Connecting}}
	}
	retained := map[string]Snapshot{}
	for name, p := range f.peers {
		w, ok := want[name]
		if !ok || p.source != w {
			same := ok && !w.ambiguous && !p.source.ambiguous && w.NodeID != "" && w.NodeID == p.source.NodeID && w.Target == p.target && w.DNSName == p.source.DNSName
			if same {
				retained[name] = p.snap
				delete(f.peers, name)
				if p.cancel != nil {
					p.cancel()
				}
			} else {
				f.removeLocked(name, p)
			}
		} else if p.snap.Stale {
			p.snap.Stale = false
			f.publishLocked(TopicUpdated, p.snap)
		}
	}
	renamed := f.self != nil && f.nameSelfLocked()
	// Publish a self rename away from a conflicting name before adding the new holder.
	if shown != nil {
		if _, collision := resolved[shown.Host]; collision {
			f.publishLocked(TopicRemoved, *shown)
			shown = nil
		}
	}
	for name, r := range resolved {
		f.addLocked(ctx, want[name], r, retained[name])
	}
	f.showSelfLocked(shown, renamed)
}

// resolution is a peer's resolved target, or why it didn't resolve.
type resolution struct {
	target client.Target
	err    error
}

func (f *manager) addLocked(ctx context.Context, w Peer, r resolution, previous Snapshot) {
	p := &peer{source: w, target: w.Target, snap: Snapshot{ListEntry: ListEntry{Host: w.Host, NodeID: w.NodeID, DNSName: w.DNSName, Endpoint: w.Target, Status: Connecting}}}
	topic := TopicAdded
	if previous.Host != "" {
		topic = TopicUpdated
		p.snap = previous
		p.snap.Status = Connecting
		p.snap.LastError = ""
		p.snap.Stale = false
	}
	if w.Offline || w.ambiguous {
		p.snap.Status = Offline
		if w.ambiguous {
			p.snap.Status = Ambiguous
			p.snap.LastError = "missing or ambiguous discovery identity"
		}
		f.peers[w.Host] = p
		f.publishLocked(topic, p.snap)
		return
	}
	target, err := r.target, r.err
	if err != nil {
		// A target that can't resolve won't later; there's nothing to retry.
		p.snap.Status, p.snap.LastError = Unreachable, err.Error()
		f.peers[w.Host] = p
		f.publishLocked(topic, p.snap)
		return
	}
	if target.Socket == "" {
		target.NodeID = w.NodeID
	}
	p.client = client.New(target)
	p.client.SetReadLimit(peerReadLimit)
	p.snap.Endpoint = target.Endpoint
	pctx, cancel := context.WithCancel(ctx)
	p.cancel = cancel
	f.peers[w.Host] = p
	f.log.Info("fleet: following a peer", "host", w.Host, "endpoint", target.Endpoint)
	f.publishLocked(topic, p.snap)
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
// publishes host.list.updated if change reports it changed something.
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
	st, err := callAs[server.Status](setup, p.client.Call, "server.status")
	if err != nil {
		return false, err
	}
	hs, err := callAs[host.Status](setup, p.client.Call, "host.status")
	if err != nil {
		return false, err
	}
	if st.HostID == "" || hs.HostID != st.HostID {
		return false, errors.New("inconsistent host identity")
	}
	// A peer without service.* or its versions, as an older one, still
	// comes online.
	services, retry := servicesOf(setup, st, p.client.Call)
	// The socket or DNS name can already lead to a replacement while
	// the periodic poll still has the old node. Verify after hydration,
	// before pairing any observations with the cached discovery ID.
	if p.source.NodeID != "" {
		f.mu.RLock()
		entry := p.snap.ListEntry
		f.mu.RUnlock()
		if gap := f.binding(setup, entry); gap != "" {
			return false, fmt.Errorf("discovery binding not verified: %s", gap)
		}
	}
	cancelSetup()
	f.online(p, st, &hs, services, retry)

	beating.Go(func() { f.heartbeat(sctx, cancel, p, stream, st.HostID, st.InstanceID) })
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
		if ev.Topic == "host.changed" {
			cctx, cancelCall := context.WithTimeout(sctx, callTimeout)
			current, err := callAs[host.Status](cctx, p.client.Call, "host.status")
			cancelCall()
			if err == nil {
				if current.HostID != st.HostID {
					return true, errors.New("the peer changed identity")
				}
				hs = &current
			}
		}
		f.event(p, ev, hs)
	}
}

// heartbeat pings p's event stream and calls its server.status every
// heartbeat, ending the session if either goes unanswered or p restarted,
// and publishing the peer's snapshot if its API revision or capabilities
// changed.
func (f *manager) heartbeat(ctx context.Context, end context.CancelCauseFunc, p *peer, stream *client.Stream, hostID, instanceID string) {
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
		var services []serviceapi.ServiceVersions
		// Versions missed while hydrating, as the list failed in a way that
		// may pass, are asked for again.
		asked, retry := f.retryingServices(p), false
		if err == nil {
			st, services, retry, err = check(cctx, p.client.Call, asked)
		}
		cancel()
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			end(fmt.Errorf("the peer stopped answering: %w", err))
			return
		case st.HostID != hostID:
			end(errors.New("the peer changed identity"))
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
	if !changed && s.APIRevision == st.APIRevision && s.APIMinRevision == st.APIMinRevision && slices.Equal(s.Capabilities, st.Capabilities) &&
		s.AtelierVersion == st.AtelierVersion && s.Commit == st.Commit && sameBoolPtr(s.Dirty, dirty) {
		return false
	}
	s.APIRevision, s.Capabilities, s.AtelierVersion = st.APIRevision, slices.Clone(st.Capabilities), st.AtelierVersion
	s.Compatibility, s.APIMinRevision = st.Compatibility(), st.APIMinRevision
	s.Commit, s.Dirty = st.Commit, dirty
	return true
}

// check is a member's heartbeat read: its server.status, and its
// service.list's versions too when asked, as when they're being retried.
// It fails only when server.status does; retry says whether to ask for the
// versions again.
func check(ctx context.Context, call caller, asked bool) (st server.Status, services []serviceapi.ServiceVersions, retry bool, err error) {
	st, err = callAs[server.Status](ctx, call, "server.status")
	if err == nil && asked {
		services, retry = servicesOf(ctx, st, call)
	}
	return st, services, retry, err
}

// callAs calls method with call without params and decodes its result
// leniently, as a newer server may add fields.
func callAs[T any](ctx context.Context, call caller, method string) (T, error) {
	var v T
	raw, err := call(ctx, method, nil)
	if err != nil {
		return v, err
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, fmt.Errorf("decoding the %s answer: %w", method, err)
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

// servicesOf lists a server's services' versions with its service.list,
// through call, when its server.status, st, says the list carries them;
// nil when it doesn't, as an older server, or the list fails or is empty.
// It reports whether to try again: only when the list failed in a way that
// may pass, not when service.* isn't supported, or the server refused or
// doesn't know it.
func servicesOf(ctx context.Context, st server.Status, call caller) (services []serviceapi.ServiceVersions, retry bool) {
	if st.APIRevision < versionsRevision {
		return nil, false
	}
	l, err := callAs[serviceapi.List](ctx, call, "service.list")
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

// online records p's hydrated state, publishing host.list.restarted first
// if it's a new instance of a peer seen before.
func (f *manager) online(p *peer, st server.Status, hs *host.Status, services []serviceapi.ServiceVersions, retryServices bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.peers[p.snap.Host] != p {
		return
	}
	s := &p.snap
	replaced := s.HostID != "" && s.HostID != st.HostID
	if replaced {
		f.publishLocked(TopicRemoved, *s)
		s.LastEvent = nil
		s.InstanceID = ""
	}
	previous := s.InstanceID
	if s.Status != Online {
		f.log.Info("fleet: peer online", "host", s.Host, "instance_id", st.InstanceID)
	}
	now := time.Now().UTC()
	s.Status, s.LastError, s.LastSeen = Online, "", &now
	s.HostID, s.InstanceID, s.APIRevision, s.AtelierVersion = st.HostID, st.InstanceID, st.APIRevision, st.AtelierVersion
	s.Compatibility, s.APIMinRevision = st.Compatibility(), st.APIMinRevision
	s.Commit, s.Dirty = st.Commit, dirtyOf(st)
	s.Capabilities = slices.Clone(st.Capabilities)
	s.HostStatus = hs
	s.Services = services
	p.retryServices = retryServices
	if previous != "" && previous != st.InstanceID {
		f.publishLocked(TopicRestarted, Restarted{Host: s.Host, PreviousInstanceID: previous, InstanceID: st.InstanceID})
	}
	if replaced {
		f.publishLocked(TopicAdded, *s)
	} else {
		f.publishLocked(TopicUpdated, *s)
	}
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
	// Session events are scoped to the initiating node. Do not relay
	// them inside unrestricted host.list snapshots or events.
	if ev.Topic == job.Topic {
		var meta struct {
			Kind string `json:"job_kind"`
		}
		if json.Unmarshal(ev.Data, &meta) == nil && (meta.Kind == "mac_test.attend" || meta.Kind == "mac_test.run" || meta.Kind == "mac_test.start") {
			return func(*Snapshot) bool { return false }
		}
	}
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
// peer's is: it watches this server's events, reads this machine (see
// readSelf), then folds in each event published on topics, re-reading
// host.status after a host.changed event, and reads it again every heartbeat. A
// watch that falls behind is started again after a pause, so a burst of
// events can't keep it reading, and this machine is read again whole.
func (f *manager) followSelf(ctx context.Context) {
	ticker := time.NewTicker(heartbeat)
	defer ticker.Stop()
	for {
		wctx, cancel := context.WithCancel(ctx)
		// Watch before reading, so no event between the two is missed.
		events := f.local.watch(wctx, topics)
		f.readSelf(ctx, true)
		f.followSelfEvents(ctx, events, ticker.C)
		cancel()
		if ctx.Err() != nil {
			return
		}
		f.log.Warn("fleet: fell behind this machine's events; reading it again")
		select {
		case <-ctx.Done():
			return
		case <-time.After(minBackoff):
		}
	}
}

// followSelfEvents folds this server's events into this machine's snapshot,
// and reads it again on each tick, until ctx is done or the watch ends. An
// event published while it reads waits in the watch, so none is applied
// out of order.
func (f *manager) followSelfEvents(ctx context.Context, events <-chan rpc.Event, tick <-chan time.Time) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-events:
			if !ok {
				return
			}
			if !followed(ev.Topic) {
				continue
			}
			var hs *host.Status
			if ev.Topic == "host.changed" {
				cctx, cancel := context.WithTimeout(ctx, callTimeout)
				if st, err := callAs[host.Status](cctx, f.local.call, "host.status"); err == nil {
					hs = &st
				}
				cancel()
			}
			f.updateSelf(hs, eventChange(ev, nil))
		case <-tick:
			f.readSelf(ctx, false)
		}
	}
}

// readSelf reads this machine's snapshot from this server, as a peer's is
// hydrated and checked: its server.status and host.status, and, when whole
// or while it failed in a way that may pass, its service.list. A
// service.list that failed in a way that may pass keeps the services known.
// If server.status fails, which in this process only a canceled context
// makes it do, nothing changes, and the next tick reads again.
func (f *manager) readSelf(ctx context.Context, whole bool) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	// As for a peer, service.list is retried only while no services are
	// known.
	f.mu.RLock()
	asked := whole || f.self == nil || f.retrySelfServices && f.self.Services == nil
	f.mu.RUnlock()
	// host.status and service.list may each take a while; neither waits
	// for the other.
	var hs *host.Status
	var reading sync.WaitGroup
	reading.Go(func() {
		if v, err := callAs[host.Status](ctx, f.local.call, "host.status"); err == nil {
			hs = &v
		}
	})
	st, services, retry, err := check(ctx, f.local.call, asked)
	reading.Wait()
	if err != nil {
		f.log.Warn("fleet: can't read this server's server.status", "err", err)
		return
	}
	f.updateSelf(hs, func(s *Snapshot) bool {
		changed := s.Status != Online || s.HostID != st.HostID || s.InstanceID != st.InstanceID
		s.Status = Online
		s.HostID, s.InstanceID = st.HostID, st.InstanceID
		changed = refreshed(s, st, nil) || changed
		if asked {
			f.retrySelfServices = retry
			if !retry && !reflect.DeepEqual(s.Services, services) {
				s.Services, changed = services, true
			}
		}
		return changed
	})
}

// updateSelf changes this machine's snapshot with change, and with hs,
// host.status as just read, if it isn't nil, then publishes what changed
// (see showSelfLocked). Its last_seen is when it last changed.
func (f *manager) updateSelf(hs *host.Status, change func(s *Snapshot) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	shown := f.selfShownLocked()
	if f.self == nil {
		f.self = &Snapshot{ListEntry: ListEntry{Host: localName(nil), Endpoint: "local", Status: Online, Self: true}}
	}
	s := f.self
	changed := change(s)
	if hs != nil {
		changed = f.setHostLocked(hs) || changed
	}
	changed = f.nameSelfLocked() || changed
	if changed {
		now := time.Now().UTC()
		s.LastSeen = &now
	}
	f.showSelfLocked(shown, changed)
}

// A fallback hostname must never displace a discovered peer.
func (f *manager) selfShownLocked() *Snapshot {
	if f.self == nil {
		return nil
	}
	s := f.self.clone()
	for f.peers[s.Host] != nil || s.Host == All || s.Host == Self {
		s.Host = "@" + s.Host
	}
	return &s
}

// showSelfLocked publishes what changed of this machine since shown, its
// snapshot as it was listed, or nil if it wasn't: host.list.added when it
// comes to be listed; host.list.removed when it no longer is; both, for
// its old snapshot and its new one, when its name changed, as for a peer
// that left and came back; else host.list.updated, if changed says
// anything did.
func (f *manager) showSelfLocked(shown *Snapshot, changed bool) {
	now := f.selfShownLocked()
	switch {
	case shown == nil && now != nil:
		f.log.Info("fleet: this machine is a member", "host", now.Host)
		f.publishLocked(TopicAdded, *now)
	case shown != nil && now == nil:
		f.publishLocked(TopicRemoved, *shown)
	case shown == nil:
	case shown.Host != now.Host:
		f.log.Info("fleet: this machine's name changed", "was", shown.Host, "host", now.Host)
		f.publishLocked(TopicRemoved, *shown)
		f.publishLocked(TopicAdded, *now)
	case changed:
		f.publishLocked(TopicUpdated, *now)
	}
}

// nameSelfLocked names this machine as the Source did, if it did,
// reporting whether its discovery identity changed.
func (f *manager) nameSelfLocked() bool {
	s, n := f.self, f.selfName
	changed := s.NodeID != n.NodeID
	s.NodeID = n.NodeID
	if n.Host == "" || s.Host == n.Host && s.DNSName == n.DNSName {
		return changed
	}
	s.Host, s.DNSName = n.Host, n.DNSName
	return true
}

// setHostLocked records host.status, hs, in this machine's snapshot,
// reporting whether it changed. Unless the Source named this machine, hs
// names it too: by its MagicDNS name, or else its hostname. A read without
// a MagicDNS name keeps the one known, as Tailscale may be briefly
// unreadable.
func (f *manager) setHostLocked(hs *host.Status) bool {
	s := f.self
	name, dns := localName(hs), hs.Tailscale.DNSName
	switch {
	case f.selfName.Host != "":
		name, dns = f.selfName.Host, f.selfName.DNSName
	case dns == "" && s.DNSName != "":
		name, dns = s.Host, s.DNSName
	}
	changed := s.Host != name || s.DNSName != dns || s.HostStatus == nil || !reflect.DeepEqual(*s.HostStatus, *hs)
	s.Host, s.DNSName, s.HostStatus = name, dns, hs
	return changed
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

func (f *manager) snapshot(host string) (Snapshot, bool) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if self := f.selfShownLocked(); self != nil && (host == Self || self.Host == host) {
		return *self, true
	}
	if p, ok := f.peers[host]; ok {
		return p.snap.clone(), true
	}
	return Snapshot{}, false
}

// snapshots copies all members and the discovery state from the same poll.
func (f *manager) snapshots() ([]Snapshot, bool) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	self := f.selfShownLocked()
	snaps := make([]Snapshot, 0, len(f.peers)+1)
	if self != nil {
		snaps = append(snaps, *self)
	}
	for _, p := range f.peers {
		snaps = append(snaps, p.snap.clone())
	}
	slices.SortFunc(snaps, func(a, b Snapshot) int { return strings.Compare(a.Host, b.Host) })
	return snaps, f.discoveryStale
}

// call forwards method with params to host and returns its result, or the
// peer's error unchanged. For this machine, it runs method on this server,
// for the same caller, as a call on server.sock's POST /rpc would. It fails with
// not_found for a host that isn't a member and unavailable for one that
// isn't online.
func (f *manager) call(ctx context.Context, host, method string, params json.RawMessage) (json.RawMessage, error) {
	change := job.StartsChange(method)
	// Never lend this relay's revision to an older caller, including
	// reads introduced with a higher minimum (such as a console link).
	verify := change || rpc.ChangesState(method) || rpc.MinRevision(method) > rpc.APIMinRevision
	if verify {
		if err := rpc.CheckRevision(ctx, method); err != nil {
			return nil, err
		}
	}
	f.mu.RLock()
	shown := f.selfShownLocked()
	self := shown != nil && (shown.Host == host || host == Self)
	p, ok := f.peers[host]
	var snap Snapshot
	if ok {
		snap = p.snap
	}
	f.mu.RUnlock()
	if self {
		if verify && host != Self {
			discovery, cancel := context.WithTimeout(ctx, callTimeout)
			gap := f.binding(discovery, shown.ListEntry)
			cancel()
			if gap != "" {
				return nil, rpc.Errorf(rpc.CodeRefused, "host membership changed: %s", gap)
			}
		}
		// As over POST /rpc, so events.subscribe and provider.register
		// can't take hold of the caller's /ws connection.
		return f.local.call(server.WithoutWS(ctx), method, params)
	}
	switch {
	case !ok:
		return nil, rpc.Errorf(rpc.CodeNotFound, "no member %q in the fleet; see host.list", host).WithField("hosts")
	case snap.Status == Ambiguous || snap.Stale:
		return nil, rpc.NewError(rpc.CodeRefused, "ambiguous or stale fleet membership")
	case snap.Status != Online:
		msg := fmt.Sprintf("peer %s is %s", host, snap.Status)
		if snap.LastError != "" {
			msg += ": " + snap.LastError
		}
		return nil, rpc.NewError(rpc.CodeUnavailable, msg)
	}
	if snap.NodeID != "" {
		discovery, cancel := context.WithTimeout(ctx, callTimeout)
		gap := f.binding(discovery, snap.ListEntry)
		cancel()
		if gap != "" {
			return nil, rpc.Errorf(rpc.CodeRefused, "cannot verify fleet membership: %s", gap)
		}
	}
	if verify || snap.NodeID != "" {
		if err := relayIdentity(ctx, p.client.Call, snap, method, verify); err != nil {
			return nil, err
		}
		if _, gap := f.memberCaller(snap.ListEntry); gap != "" {
			return nil, rpc.Errorf(rpc.CodeRefused, "fleet membership changed for %s", host)
		}
	}
	result, err := p.client.ForHost(snap.HostID).Call(ctx, method, params)
	if change {
		var lost *client.LostReply
		if errors.As(err, &lost) {
			return nil, UnknownAcceptance(host, method, snap.HostID, err)
		}
		if err == nil && !job.ValidAcceptance(result, method, snap.HostID) {
			return nil, UnknownAcceptance(host, method, snap.HostID, rpc.NewError(rpc.CodeUnavailable, "invalid acceptance reply"))
		}
	}
	return result, err
}

// Revision 9 added identity to server.ping. Select the preflight from the
// hydrated revision, never by retrying a failed or inconsistent ping.
func relayIdentity(ctx context.Context, call caller, snap Snapshot, method string, change bool) error {
	var hostID, instanceID string
	if !change && snap.APIRevision >= 9 {
		pong, err := callAs[server.Pong](ctx, call, "server.ping")
		if err != nil {
			return err
		}
		if !pong.Pong || pong.APIRevision < 9 {
			return rpc.Errorf(rpc.CodeRefused, "cannot verify server.ping identity for %s", snap.Host)
		}
		hostID, instanceID = pong.HostID, pong.InstanceID
	} else {
		live, err := callAs[server.Status](ctx, call, "server.status")
		if err != nil {
			return err
		}
		if change && (live.Compatibility() != "compatible" || live.APIRevision < rpc.MinRevision(method)) {
			return rpc.Errorf(rpc.CodeNotSupported, "incompatible API revision on %s. Upgrade Atelier on that machine before making changes", snap.Host)
		}
		hostID, instanceID = live.HostID, live.InstanceID
	}
	if hostID == "" || hostID != snap.HostID || instanceID == "" || instanceID != snap.InstanceID {
		return rpc.Errorf(rpc.CodeRefused, "host identity changed for %s", snap.Host)
	}
	return nil
}

// UnknownAcceptance names the destination even when the relay itself lost
// contact. Use host.call again only for reads, including for the self member.
func UnknownAcceptance(host, method, hostID string, err error) *rpc.Error {
	cause := rpc.AsError(err)
	check := job.StateCheck(method)
	var hint string
	if method == "mac_test.run" || method == "mac_test.start" {
		hint = fmt.Sprintf(`On the same relay, use host.call with "hosts":[%q] to inspect job.list. Do not replay or switch Macs.`, host)
	} else if method == "mac_test.validate" || method == "mac_test.pull" || method == "mac_test.attend" {
		// A local caller can relay to itself. Only the local socket can
		// check validation readiness after an uncertain start.
		hint = "Check job.list and mac_test.status on that Mac's local socket."
	} else {
		read := strings.Replace(strings.TrimPrefix(check, "api call "), " ", ".", 1)
		if method == "atelier.update" {
			read = "atelier.version"
		}
		hint = fmt.Sprintf(`On the same relay, use host.call with "hosts":[%q] to check job.list and %s.`, host, read)
	}
	report := rpc.Errorf(cause.Data.Code, "%s acceptance unknown on %s. The change may have started. %s Similar jobs or missing history cannot establish whether this request ran. Do not repeat it automatically. %s", method, host, hint, cause.Message)
	report.Data.Acceptance, report.Data.Target, report.Data.HostID, report.Data.StateCheck = "unknown", host, hostID, check
	return report
}
