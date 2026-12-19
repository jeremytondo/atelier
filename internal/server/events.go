package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
)

// Event delivery over /ws.
//
// Each connection has one bounded queue, shared by responses and events, and
// one writer, so whatever a connection is sent arrives in the order it was
// queued: a subscription's events in publish order, none before the
// events.subscribe response, and none after the events.unsubscribe response.
// Publish never waits for a connection: if one's queue is full, the client
// isn't reading, and the server drops the connection, closing it with
// websocket.StatusPolicyViolation, rather than block publishers or skip
// events silently. A client that's dropped reconnects and subscribes again,
// fetching current state first if it needs to catch up.

const (
	// capEvents is events.*'s capability. It's always live; the methods
	// themselves refuse calls that don't come over /ws.
	capEvents = "events"
	// wsEventQueue bounds the events a connection may have waiting for the
	// client to read them before it's dropped as too slow.
	wsEventQueue = 256
	// maxSubscriptions bounds one connection's subscriptions, and maxFilters
	// one subscription's topic filters.
	maxSubscriptions = 64
	maxFilters       = 32
)

// Topics are dotted snake_case names, such as job.event or host.list.updated.
var topicName = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)*$`)

// validFilter reports whether f is a topic filter: a topic name, a topic name
// followed by .* for every topic under it, or * for every topic.
func validFilter(f string) bool {
	if f == "*" {
		return true
	}
	return topicName.MatchString(strings.TrimSuffix(f, ".*"))
}

// matchFilter reports whether filter f matches topic.
func matchFilter(f, topic string) bool {
	if f == "*" {
		return true
	}
	if prefix, ok := strings.CutSuffix(f, "*"); ok {
		return strings.HasPrefix(topic, prefix)
	}
	return f == topic
}

type subscription struct {
	id      string
	filters []string
	seq     uint64
	// active is false until the events.subscribe response is queued, so no
	// event can overtake it and none published after it is missed.
	active bool
}

func (sub *subscription) matches(topic string) bool { return matchesAny(sub.filters, topic) }

// matchesAny reports whether any of filters matches topic.
func matchesAny(filters []string, topic string) bool {
	for _, f := range filters {
		if matchFilter(f, topic) {
			return true
		}
	}
	return false
}

// bus routes published events to subscribed /ws connections, and to what
// watches them in this process.
type bus struct {
	mu sync.Mutex
	// conns holds each connection's subscriptions by ID, for connections
	// that have any.
	conns map[*wsConn]map[string]*subscription
	// watchers are the Watch channels still open.
	watchers map[*watcher]struct{}
}

// watcher is one Watch: its filters and its channel.
type watcher struct {
	ctx     context.Context
	filters []string
	ch      chan rpc.Event
	// stop unregisters the call that unwatches it when its context ends.
	stop func() bool
}

func newBus() *bus {
	return &bus{conns: map[*wsConn]map[string]*subscription{}, watchers: map[*watcher]struct{}{}}
}

// unwatchLocked closes w's channel, unless it's closed already. b.mu must be held.
func (b *bus) unwatchLocked(w *watcher) {
	if _, ok := b.watchers[w]; ok {
		delete(b.watchers, w)
		close(w.ch)
		if w.stop != nil {
			w.stop()
		}
	}
}

// removeConn removes all of a connection's subscriptions.
func (b *bus) removeConn(c *wsConn) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.conns, c)
}

// subscribe adds an inactive subscription to c; activate starts delivery.
func (b *bus) subscribe(c *wsConn, filters []string) (*subscription, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	subs, ok := b.conns[c]
	if !ok {
		subs = map[string]*subscription{}
		b.conns[c] = subs
	}
	if len(subs) >= maxSubscriptions {
		return nil, rpc.Errorf(rpc.CodeRefused, "a connection may have at most %d subscriptions; unsubscribe from one first", maxSubscriptions)
	}
	sub := &subscription{id: newSubscriptionID(), filters: filters}
	subs[sub.id] = sub
	return sub, nil
}

// activate queues resp, the events.subscribe response, for c and starts
// sub's delivery at once, so the events published after the response
// follow it.
func (b *bus) activate(c *wsConn, sub *subscription, resp []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if resp != nil && !c.trySend(resp) {
		b.drop(c)
		return
	}
	sub.active = true
}

// drop disconnects c for falling behind. b.mu must be held.
func (b *bus) drop(c *wsConn) {
	delete(b.conns, c)
	c.drop()
}

// unsubscribe removes c's subscription id, reporting whether it had one.
func (b *bus) unsubscribe(c *wsConn, id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	subs := b.conns[c]
	if _, ok := subs[id]; !ok {
		return false
	}
	delete(subs, id)
	if len(subs) == 0 {
		delete(b.conns, c)
	}
	return true
}

// publish queues the event for every active subscription it matches,
// dropping any connection whose queue is full. It never blocks on a
// connection.
func (b *bus) publish(topic string, data json.RawMessage) { b.deliver(topic, data, nil) }
func (b *bus) deliver(topic string, data json.RawMessage, visible func(context.Context) bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	// Stamped under the lock, so time order matches seq order.
	now := time.Now().UTC()
	for c, subs := range b.conns {
		if visible != nil && !visible(c.ctx) {
			continue
		}
		for _, sub := range subs {
			if !sub.active || !sub.matches(topic) {
				continue
			}
			sub.seq++
			msg, err := json.Marshal(rpc.EventNotification{
				JSONRPC: "2.0",
				Method:  rpc.EventMethod,
				Params:  rpc.Event{SubscriptionID: sub.id, Topic: topic, Seq: sub.seq, Time: now, Data: data},
			})
			if err != nil {
				continue // data is already valid JSON, so this can't happen
			}
			if !c.trySend(msg) {
				b.drop(c)
				break
			}
		}
	}
	for w := range b.watchers {
		if !matchesAny(w.filters, topic) || visible != nil && !visible(w.ctx) {
			continue
		}
		select {
		case w.ch <- rpc.Event{Topic: topic, Time: now, Data: data}:
		default:
			b.unwatchLocked(w)
		}
	}
}

func newSubscriptionID() string {
	var b [12]byte
	rand.Read(b[:])
	return "sub_" + hex.EncodeToString(b[:])
}

// Publish sends an event on topic to every /ws subscriber whose filters
// match it. data is marshaled as the event's payload. Publish never blocks:
// a subscriber too slow to keep up is disconnected instead. It fails only if
// topic isn't a dotted snake_case name or data can't be marshaled.
func (s *Server) Publish(topic string, data any) error {
	if !topicName.MatchString(topic) {
		return fmt.Errorf("publish: invalid topic %q", topic)
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("publish %s: %w", topic, err)
	}
	if ev, ok := data.(job.Event); ok {
		s.bus.deliver(topic, raw, func(ctx context.Context) bool { return s.jobs.Visible(ctx, ev.JobKind, ev.Scope) })
	} else {
		s.bus.publish(topic, raw)
	}
	return nil
}

// Watch sends the events published on topics that filters match to the
// channel it returns, in publish order, for what runs in this server's
// process, such as the fleet following this machine. The events have no
// subscription_id or seq: as with a /ws subscriber, an event is never
// skipped, since the channel is closed when its receiver falls wsEventQueue
// events behind, and when ctx is done. A receiver whose channel closed
// while ctx isn't done watches again, and reads current state first if it
// needs to catch up. An invalid filter is a programmer's error: Watch
// panics.
func (s *Server) Watch(ctx context.Context, filters []string) <-chan rpc.Event {
	for _, f := range filters {
		if !validFilter(f) {
			panic(fmt.Sprintf("server: Watch with an invalid topic filter %q", f))
		}
	}
	w := &watcher{ctx: ctx, filters: slices.Clone(filters), ch: make(chan rpc.Event, wsEventQueue)}
	s.bus.mu.Lock()
	defer s.bus.mu.Unlock()
	s.bus.watchers[w] = struct{}{}
	// Set under the lock, before an overflow can unwatch it; AfterFunc's
	// own lock waits for this one if ctx is already done.
	w.stop = context.AfterFunc(ctx, func() {
		s.bus.mu.Lock()
		defer s.bus.mu.Unlock()
		s.bus.unwatchLocked(w)
	})
	return w.ch
}

// SubscribeParams is events.subscribe's params.
type SubscribeParams struct {
	Topics []string `json:"topics" doc:"Topic filters: a topic such as job.event, a prefix such as host.list.* for every topic under it at any depth, or * for every topic."`
}

// Subscription is events.subscribe's result.
type Subscription struct {
	SubscriptionID string `json:"subscription_id" doc:"Names the subscription in its events and in events.unsubscribe."`
}

// UnsubscribeParams is events.unsubscribe's params.
type UnsubscribeParams struct {
	SubscriptionID string `json:"subscription_id" doc:"A subscription this connection made."`
}

// Unsubscribed is events.unsubscribe's result.
type Unsubscribed struct {
	Unsubscribed bool `json:"unsubscribed" doc:"Always true."`
}

func (s *Server) registerEvents() {
	const exampleID = "sub_9f2c41d07a3be8156c0d42aa"
	rpc.Register(s.reg, rpc.Spec{
		Name:    "events.subscribe",
		Summary: "Subscribe to live events whose topics match the filters. From the CLI, run atelier events.",
		Description: "Only over GET /ws. The server then sends a JSON-RPC notification for each matching event: " +
			`{"jsonrpc":"2.0","method":"event","params":{"subscription_id":"sub_…","topic":"job.event","seq":1,"time":"2026-12-02T15:04:05Z","data":{…}}}.`,
		Notes: []string{
			"Filters: an exact topic (job.event), a prefix (host.list.* matches host.list.ready and host.list.updated, but not host.list), or * for everything. Topics are dotted snake_case names; the namespaces are job.* (job.event, job.log and owner-only job.private.event, job.private.log), host.list.* (host.list.ready, host.list.added, host.list.updated, host.list.removed, host.list.restarted), provider.* (provider.registered, provider.unregistered) and service.versions, published when the managed services' versions change.",
			"Events arrive in publish order, never before this call's response. seq counts each subscription's events from 1, so a gap means events were missed.",
			"An event matching several of a connection's subscriptions is sent once for each.",
			fmt.Sprintf("A client that falls %d events behind is disconnected with close code 1008 (policy violation) rather than skipped silently; reconnect, subscribe again and refetch state.", wsEventQueue),
			"Subscriptions end with the connection.",
		},
		Examples: []rpc.Example{
			{Title: "Fleet and job events", Params: SubscribeParams{Topics: []string{"host.list.*", "job.*"}}, Result: Subscription{SubscriptionID: exampleID}},
			{Title: "Everything", Params: SubscribeParams{Topics: []string{"*"}}, Result: Subscription{SubscriptionID: exampleID}},
		},
		Safety:        rpc.ReadOnly,
		Capability:    capEvents,
		WebSocketOnly: true,
	}, func(ctx context.Context, p SubscribeParams) (Subscription, error) {
		wc := wsCallFromContext(ctx)
		switch {
		case len(p.Topics) == 0:
			return Subscription{}, rpc.NewError(rpc.CodeBadRequest, "topics must name at least one topic filter").WithField("topics")
		case len(p.Topics) > maxFilters:
			return Subscription{}, rpc.Errorf(rpc.CodeBadRequest, "topics may hold at most %d filters", maxFilters).WithField("topics")
		}
		for i, f := range p.Topics {
			if !validFilter(f) {
				return Subscription{}, rpc.Errorf(rpc.CodeBadRequest, "topic filter %q must be a dotted snake_case topic, a topic followed by .*, or *", f).WithField(fmt.Sprintf("topics[%d]", i))
			}
		}
		sub, err := s.bus.subscribe(wc.conn, p.Topics)
		if err != nil {
			return Subscription{}, err
		}
		wc.subscribed = sub
		return Subscription{SubscriptionID: sub.id}, nil
	})

	rpc.Register(s.reg, rpc.Spec{
		Name:        "events.unsubscribe",
		Summary:     "End a subscription this connection made.",
		Description: "Only over GET /ws. No events for the subscription arrive after this call's response.",
		Examples: []rpc.Example{
			{Title: "Unsubscribe", Params: UnsubscribeParams{SubscriptionID: exampleID}, Result: Unsubscribed{Unsubscribed: true}},
		},
		Safety:        rpc.ReadOnly,
		Capability:    capEvents,
		WebSocketOnly: true,
	}, func(ctx context.Context, p UnsubscribeParams) (Unsubscribed, error) {
		wc := wsCallFromContext(ctx)
		if !s.bus.unsubscribe(wc.conn, p.SubscriptionID) {
			return Unsubscribed{}, rpc.Errorf(rpc.CodeNotFound, "this connection has no subscription %q", p.SubscriptionID).WithField("subscription_id")
		}
		return Unsubscribed{Unsubscribed: true}, nil
	})
}
