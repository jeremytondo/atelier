package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/go-cmp/cmp"

	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil"
)

// wsMsg is one message a /ws client received: a response or an event.
type wsMsg struct {
	resp  *rpc.Response
	event *rpc.Event
}

// eventClient is a /ws client that reads in the background, keeping
// everything it receives in order.
type eventClient struct {
	t    *testing.T
	conn *websocket.Conn
	msgs chan wsMsg
	done chan struct{}
	err  error // why reading stopped, once done is closed
	id   int
	// pending holds events received while waiting for a response.
	pending []rpc.Event
}

func dialEvents(t *testing.T, c *client, header http.Header) *eventClient {
	t.Helper()
	conn, _, err := wsDial(t, c, header)
	if err != nil {
		t.Fatal(err)
	}
	conn.SetReadLimit(-1)
	ec := &eventClient{t: t, conn: conn, msgs: make(chan wsMsg, 8192), done: make(chan struct{})}
	t.Cleanup(ec.close)
	go ec.readLoop()
	return ec
}

func (ec *eventClient) readLoop() {
	defer close(ec.done)
	for {
		_, data, err := ec.conn.Read(context.Background())
		if err != nil {
			ec.err = err
			return
		}
		var probe struct {
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(data, &probe); err != nil {
			ec.err = fmt.Errorf("decoding %q: %w", data, err)
			return
		}
		var m wsMsg
		if probe.Method != "" {
			if probe.Method != "event" {
				ec.err = fmt.Errorf("unexpected notification %q", data)
				return
			}
			m.event = new(rpc.Event)
			if err := json.Unmarshal(probe.Params, m.event); err != nil {
				ec.err = err
				return
			}
		} else {
			m.resp = new(rpc.Response)
			if err := json.Unmarshal(data, m.resp); err != nil {
				ec.err = err
				return
			}
		}
		ec.msgs <- m
	}
}

// close closes the connection and waits for the reader to stop.
func (ec *eventClient) close() {
	ec.conn.Close(websocket.StatusNormalClosure, "")
	ec.conn.CloseNow()
	<-ec.done
}

func (ec *eventClient) next() wsMsg {
	ec.t.Helper()
	select {
	case m := <-ec.msgs:
		return m
	case <-ec.done:
		select {
		case m := <-ec.msgs:
			return m
		default:
		}
		ec.t.Fatalf("connection ended: %v", ec.err)
	case <-time.After(10 * time.Second):
		ec.t.Fatal("timed out waiting for a message")
	}
	panic("unreachable")
}

// call makes a call, keeping the events that arrive before its response in
// pending.
func (ec *eventClient) call(method string, params any) rpc.Response {
	ec.t.Helper()
	ec.id++
	req, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": ec.id, "method": method, "params": params})
	if err != nil {
		ec.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := ec.conn.Write(ctx, websocket.MessageText, req); err != nil {
		ec.t.Fatal(err)
	}
	for {
		m := ec.next()
		if m.event != nil {
			ec.pending = append(ec.pending, *m.event)
			continue
		}
		if string(m.resp.ID) != fmt.Sprint(ec.id) {
			ec.t.Fatalf("response %s, want id %d", m.resp.ID, ec.id)
		}
		return *m.resp
	}
}

func (ec *eventClient) subscribe(topics ...string) string {
	ec.t.Helper()
	r := ec.call("events.subscribe", SubscribeParams{Topics: topics})
	id := result[Subscription](ec.t, r).SubscriptionID
	if !strings.HasPrefix(id, "sub_") {
		ec.t.Fatalf("subscription_id = %q", id)
	}
	return id
}

func (ec *eventClient) nextEvent() rpc.Event {
	ec.t.Helper()
	if len(ec.pending) > 0 {
		e := ec.pending[0]
		ec.pending = ec.pending[1:]
		return e
	}
	m := ec.next()
	if m.event == nil {
		ec.t.Fatalf("got response %+v, want an event", m.resp)
	}
	return *m.event
}

// eventsUntil returns the events received up to and including the first on
// topic from subscription sub.
func (ec *eventClient) eventsUntil(sub, topic string) []rpc.Event {
	ec.t.Helper()
	var events []rpc.Event
	for {
		e := ec.nextEvent()
		events = append(events, e)
		if e.SubscriptionID == sub && e.Topic == topic {
			return events
		}
	}
}

func publish(t *testing.T, s *Server, topic string, data any) {
	t.Helper()
	if err := s.Publish(topic, data); err != nil {
		t.Fatal(err)
	}
}

type payload struct {
	P int `json:"p"`
	N int `json:"n"`
}

func data(t *testing.T, e rpc.Event) payload {
	t.Helper()
	var p payload
	if err := json.Unmarshal(e.Data, &p); err != nil {
		t.Fatalf("event data %s: %v", e.Data, err)
	}
	return p
}

func (s *Server) busConns() map[*wsConn]int {
	s.bus.mu.Lock()
	defer s.bus.mu.Unlock()
	conns := map[*wsConn]int{}
	for c, subs := range s.bus.conns {
		conns[c] = len(subs)
	}
	return conns
}

func TestEventsFilteredDelivery(t *testing.T) {
	ts := newTestServer(t, nil)
	tests := []struct {
		name    string
		c       *client
		header  http.Header
		filters []string
		want    []string // topics, in order
	}{
		{"exact", ts.socket, nil, []string{"host.changed"}, []string{"host.changed", "host.changed"}},
		{"prefix", ts.serve, nil, []string{"host.*"}, []string{"host.changed", "host.disk.full", "host.list.updated", "host.list.removed", "host.changed"}},
		{"several", ts.socket, nil, []string{"job.*", "host.list.updated"}, []string{"job.event", "host.list.updated", "job.event"}},
		{"all", ts.socket, nil, []string{"*"}, []string{"host.changed", "job.event", "host.disk.full", "host.list.updated", "host.list.removed", "host", "hostname.changed", "job.event", "host.changed"}},
	}
	type sub struct {
		ec         *eventClient
		main, sync string
	}
	subs := make([]sub, len(tests))
	for i, tt := range tests {
		ec := dialEvents(t, tt.c, tt.header)
		subs[i] = sub{ec: ec, main: ec.subscribe(tt.filters...), sync: ec.subscribe("sync")}
	}

	topics := []string{"host.changed", "job.event", "host.disk.full", "host.list.updated", "host.list.removed", "host", "hostname.changed", "job.event", "host.changed"}
	for n, topic := range topics {
		publish(t, ts.Server, topic, payload{N: n})
	}
	publish(t, ts.Server, "sync", nil)

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := subs[i]
			s.ec.t = t
			events := s.ec.eventsUntil(s.sync, "sync")
			events = events[:len(events)-1]
			var gotTopics []string
			var last time.Time
			for j, e := range events {
				if tt.name == "all" && e.Topic == "sync" {
					continue // the * subscription matches sync too
				}
				gotTopics = append(gotTopics, e.Topic)
				if e.SubscriptionID != s.main {
					t.Errorf("event %d subscription_id = %q, want %q", j, e.SubscriptionID, s.main)
				}
				if e.Seq != uint64(j+1) {
					t.Errorf("event %d seq = %d, want %d", j, e.Seq, j+1)
				}
				if e.Time.IsZero() || e.Time.Before(last) {
					t.Errorf("event %d time = %v after %v", j, e.Time, last)
				}
				last = e.Time
			}
			if diff := cmp.Diff(tt.want, gotTopics); diff != "" {
				t.Errorf("topics (-want +got):\n%s", diff)
			}
			// The data is each topic's index in the publish order.
			var ns []int
			for _, e := range events {
				if e.Topic != "sync" {
					ns = append(ns, data(t, e).N)
				}
			}
			for j := 1; j < len(ns); j++ {
				if ns[j] <= ns[j-1] {
					t.Errorf("events out of order: %v", ns)
				}
			}
		})
	}
}

func TestEventsOrderedUnderConcurrentPublishers(t *testing.T) {
	ts := newTestServer(t, nil)
	a, b := dialEvents(t, ts.socket, nil), dialEvents(t, ts.socket, nil)
	subA, subB := a.subscribe("*"), b.subscribe("load.*")

	// Each connection's queue holds every event, so no reader falls behind
	// however the publishers and the writers are scheduled.
	const publishers, each = 4, wsEventQueue/4 - 1
	var wg sync.WaitGroup
	for p := range publishers {
		wg.Go(func() {
			for n := range each {
				if err := ts.Publish("load.tick", payload{P: p, N: n}); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	publish(t, ts.Server, "load.done", nil)

	var orders [][]payload
	for _, c := range []struct {
		ec  *eventClient
		sub string
	}{{a, subA}, {b, subB}} {
		events := c.ec.eventsUntil(c.sub, "load.done")
		if len(events) != publishers*each+1 {
			t.Fatalf("got %d events, want %d", len(events), publishers*each+1)
		}
		next := make([]int, publishers)
		var order []payload
		for i, e := range events[:len(events)-1] {
			if e.Seq != uint64(i+1) {
				t.Fatalf("event %d seq = %d", i, e.Seq)
			}
			d := data(t, e)
			if d.N != next[d.P] {
				t.Fatalf("publisher %d: got event %d, want %d", d.P, d.N, next[d.P])
			}
			next[d.P]++
			order = append(order, d)
		}
		orders = append(orders, order)
	}
	if diff := cmp.Diff(orders[0], orders[1]); diff != "" {
		t.Errorf("subscribers saw different orders (-a +b):\n%s", diff)
	}
}

func TestEventsUnsubscribe(t *testing.T) {
	ts := newTestServer(t, nil)
	ec := dialEvents(t, ts.socket, nil)
	syncSub := ec.subscribe("sync")

	// Events published while subscribing never overtake the response.
	stop := make(chan struct{})
	spamming := make(chan struct{})
	go func() {
		defer close(spamming)
		for n := 0; ; n++ {
			select {
			case <-stop:
				return
			default:
			}
			ts.Publish("host.spam", payload{N: n})
			time.Sleep(50 * time.Microsecond)
		}
	}()
	exact := ec.subscribe("host.changed")
	all := ec.subscribe("host.*")
	if len(ec.pending) != 0 {
		t.Errorf("events arrived before the subscribe responses: %+v", ec.pending)
	}
	if e := ec.nextEvent(); e.SubscriptionID != all || e.Topic != "host.spam" || e.Seq != 1 {
		t.Errorf("first event = %+v, want host.spam seq 1 on %s", e, all)
	}

	// No events for a subscription follow the unsubscribe response, even
	// while they're being published.
	r := ec.call("events.unsubscribe", UnsubscribeParams{SubscriptionID: all})
	if !result[Unsubscribed](t, r).Unsubscribed {
		t.Errorf("unsubscribe = %s", r.Result)
	}
	ec.pending = nil // these arrived before the response, which is fine
	publish(t, ts.Server, "host.changed", payload{N: -1})
	publish(t, ts.Server, "sync", nil)
	close(stop)
	<-spamming
	events := ec.eventsUntil(syncSub, "sync")
	want := []rpc.Event{{SubscriptionID: exact, Topic: "host.changed", Seq: 1}, {SubscriptionID: syncSub, Topic: "sync", Seq: 1}}
	if diff := cmp.Diff(want, events, cmp.FilterPath(func(p cmp.Path) bool {
		f := p.Last().String()
		return f == ".Time" || f == ".Data"
	}, cmp.Ignore())); diff != "" {
		t.Errorf("events after unsubscribing (-want +got):\n%s", diff)
	}

	other := dialEvents(t, ts.socket, nil)
	theirs := other.subscribe("host.*")
	for _, id := range []string{all, "sub_nope", theirs} {
		r := ec.call("events.unsubscribe", UnsubscribeParams{SubscriptionID: id})
		if r.Error == nil || r.Error.Data.Code != rpc.CodeNotFound || r.Error.Data.Field != "subscription_id" {
			t.Errorf("unsubscribing %s = %+v, want not_found", id, r)
		}
	}
	// The other connection's subscription survives.
	publish(t, ts.Server, "host.changed", nil)
	if e := other.nextEvent(); e.SubscriptionID != theirs || e.Topic != "host.changed" {
		t.Errorf("other connection's event = %+v", e)
	}
}

// An event published as soon as the events.subscribe response arrives is
// delivered.
func TestEventsPublishRightAfterSubscribe(t *testing.T) {
	ts := newTestServer(t, nil)
	ec := dialEvents(t, ts.socket, nil)
	for n := range 200 {
		id := ec.subscribe("host.changed")
		publish(t, ts.Server, "host.changed", payload{N: n})
		if e := ec.nextEvent(); e.SubscriptionID != id || e.Seq != 1 || data(t, e).N != n {
			t.Fatalf("event = %+v, want seq 1 on %s", e, id)
		}
		if r := ec.call("events.unsubscribe", UnsubscribeParams{SubscriptionID: id}); r.Error != nil {
			t.Fatalf("unsubscribe = %+v", r.Error)
		}
	}
}

func TestEventsDisconnectCleansUp(t *testing.T) {
	ts := newTestServer(t, nil)
	// Warm up both sockets, so the HTTP machinery's goroutines count in the
	// baseline.
	dialEvents(t, ts.socket, nil).close()
	dialEvents(t, ts.serve, nil).close()
	waitWS(t, ts.Server)
	baseline := runtime.NumGoroutine()

	var clients []*eventClient
	for range 3 {
		ec := dialEvents(t, ts.socket, nil)
		ec.subscribe("host.*")
		ec.subscribe("*")
		clients = append(clients, ec)
	}
	ws := dialEvents(t, ts.serve, nil)
	ws.subscribe("job.*")
	clients = append(clients, ws)
	for _, n := range ts.busConns() {
		if n == 0 {
			t.Errorf("a connection has no subscriptions: %v", ts.busConns())
		}
	}
	if n := len(ts.busConns()); n != 4 {
		t.Fatalf("bus has %d connections, want 4", n)
	}
	publish(t, ts.Server, "host.changed", nil)
	for _, ec := range clients[:3] {
		ec.nextEvent()
		ec.nextEvent()
	}

	// One goes abruptly, one mid-stream, the rest cleanly.
	clients[0].conn.CloseNow()
	<-clients[0].done
	for n := range 100 {
		publish(t, ts.Server, "host.load", payload{N: n})
	}
	for _, ec := range clients[1:] {
		ec.close()
	}

	waitWS(t, ts.Server)
	if n := len(ts.busConns()); n != 0 {
		t.Errorf("bus has %d connections after they all closed", n)
	}
	publish(t, ts.Server, "host.changed", nil) // nobody to deliver to
	testutil.WaitFor(t, 5*time.Second, func() bool { return runtime.NumGoroutine() <= baseline })
	if t.Failed() {
		buf := make([]byte, 1<<20)
		t.Logf("goroutines:\n%s", buf[:runtime.Stack(buf, true)])
	}
}

// waitWS waits for the server to finish with every /ws connection.
func waitWS(t *testing.T, s *Server) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		s.ws.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for /ws connections to end")
	}
}

func TestEventsSlowConsumer(t *testing.T) {
	ts := newTestServer(t, nil)

	// The slow client subscribes and then stops reading.
	slow, _, err := wsDial(t, ts.socket, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer slow.CloseNow()
	slow.SetReadLimit(-1)
	r := wsCall(t, slow, `{"jsonrpc":"2.0","id":1,"method":"events.subscribe","params":{"topics":["load"]}}`)
	slowSub := result[Subscription](t, r).SubscriptionID
	fast := dialEvents(t, ts.socket, nil)
	fastSub := fast.subscribe("after")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var seq uint64
	readEvent := func(data []byte) {
		t.Helper()
		var n struct{ Params rpc.Event }
		if err := json.Unmarshal(data, &n); err != nil {
			t.Fatal(err)
		}
		if seq++; n.Params.Seq != seq || n.Params.SubscriptionID != slowSub {
			t.Fatalf("slow client event = seq %d on %s, want seq %d on %s", n.Params.Seq, n.Params.SubscriptionID, seq, slowSub)
		}
	}
	// It reads one event first, so it's known to get some.
	publish(t, ts.Server, "load", nil)
	if _, data, err := slow.Read(ctx); err != nil {
		t.Fatal(err)
	} else {
		readEvent(data)
	}

	// Publishing far more than the slow client can buffer never blocks.
	pad := strings.Repeat("x", 2048)
	published := make(chan struct{})
	go func() {
		defer close(published)
		for n := range 4000 {
			ts.Publish("load", map[string]any{"n": n, "pad": pad})
		}
	}()
	select {
	case <-published:
	case <-time.After(10 * time.Second):
		t.Fatal("Publish blocked on a slow subscriber")
	}

	// The slow client gets what was queued, in order and without gaps, then
	// a close that says why.
	for {
		_, data, err := slow.Read(ctx)
		if err != nil {
			var ce websocket.CloseError
			if !errors.As(err, &ce) || ce.Code != websocket.StatusPolicyViolation || !strings.Contains(ce.Reason, "overflowed") {
				t.Errorf("slow client ended with %v, want a policy violation close", err)
			}
			break
		}
		readEvent(data)
	}
	if seq > 4000 {
		t.Errorf("slow client got %d events before being dropped", seq)
	}
	testutil.WaitFor(t, 5*time.Second, func() bool { return len(ts.busConns()) == 1 })

	// Others carry on.
	publish(t, ts.Server, "after", nil)
	if e := fast.nextEvent(); e.SubscriptionID != fastSub || e.Seq != 1 {
		t.Errorf("fast client event = %+v", e)
	}
}

func TestEventsNeedWebSocket(t *testing.T) {
	ts := newTestServer(t, nil)
	for _, tt := range []struct {
		method string
		params any
	}{
		{"events.subscribe", SubscribeParams{Topics: []string{"*"}}},
		{"events.unsubscribe", UnsubscribeParams{SubscriptionID: "sub_x"}},
	} {
		for _, c := range []struct {
			name   string
			c      *client
			header http.Header
		}{{"server.sock", ts.socket, nil}, {"tailnet", ts.serve, nil}} {
			_, r := c.c.call(t, tt.method, tt.params, c.header)
			if r.Error == nil || r.Error.Data.Code != rpc.CodeNotSupported || !strings.Contains(r.Error.Message, "only works over GET /ws") {
				t.Errorf("%s over POST /rpc on %s = %+v, want not_supported", tt.method, c.name, r)
			}
		}
	}
	if _, err := ts.Registry().Call(context.Background(), "events.subscribe", json.RawMessage(`{"topics":["*"]}`)); err == nil || err.(*rpc.Error).Data.Code != rpc.CodeNotSupported {
		t.Errorf("events.subscribe in process = %v, want not_supported", err)
	}

	// The events capability is live on both connections, but only /ws can subscribe.
	ec := dialEvents(t, ts.socket, nil)
	doc := result[rpc.MethodDoc](t, ec.call("help.method", map[string]string{"method": "events.subscribe"}))
	if !doc.Available || doc.Capability != "events" || doc.Safety != rpc.ReadOnly {
		t.Errorf("help.method over /ws = available %v, capability %q, safety %s", doc.Available, doc.Capability, doc.Safety)
	}
	_, r := ts.socket.call(t, "help.method", map[string]string{"method": "events.unsubscribe"}, nil)
	if doc := result[rpc.MethodDoc](t, r); doc.Available {
		t.Error("help.method over POST /rpc says events.unsubscribe is available")
	}
}

func TestEventsBadRequests(t *testing.T) {
	ts := newTestServer(t, nil)
	ec := dialEvents(t, ts.socket, nil)
	many := make([]string, maxFilters+1)
	for i := range many {
		many[i] = "host.changed"
	}
	for _, tt := range []struct {
		params any
		field  string
	}{
		{map[string]any{}, "topics"},
		{map[string]any{"topics": []string{}}, "topics"},
		{map[string]any{"topics": many}, "topics"},
		{map[string]any{"topics": []string{"host.*", ""}}, "topics[1]"},
		{map[string]any{"topics": []string{"host.**"}}, "topics[0]"},
		{map[string]any{"topics": []string{"Host"}}, "topics[0]"},
		{map[string]any{"topics": []string{"host."}}, "topics[0]"},
		{map[string]any{"topics": []string{"*.changed"}}, "topics[0]"},
		{map[string]any{"topics": []string{"host.*.changed"}}, "topics[0]"},
		{map[string]any{"topics": []string{"host*"}}, "topics[0]"},
		{map[string]any{"topics": []string{".*"}}, "topics[0]"},
		{map[string]any{"topics": []string{"*"}, "extra": 1}, "extra"},
	} {
		r := ec.call("events.subscribe", tt.params)
		if r.Error == nil || r.Error.Data.Code != rpc.CodeBadRequest || r.Error.Data.Field != tt.field {
			t.Errorf("events.subscribe %v = %+v, want bad_request on %s", tt.params, r, tt.field)
		}
	}
	for range maxSubscriptions {
		ec.subscribe("*")
	}
	if r := ec.call("events.subscribe", SubscribeParams{Topics: []string{"*"}}); r.Error == nil || r.Error.Data.Code != rpc.CodeRefused {
		t.Errorf("subscription %d = %+v, want refused", maxSubscriptions+1, r)
	}

	for _, topic := range []string{"", "host.*", "*", "Host", "host..changed", "host."} {
		if err := ts.Publish(topic, nil); err == nil {
			t.Errorf("Publish(%q) succeeded", topic)
		}
	}
	if err := ts.Publish("host.changed", func() {}); err == nil {
		t.Error("Publish of unmarshalable data succeeded")
	}
}

func TestMatchFilter(t *testing.T) {
	for _, tt := range []struct {
		filter, topic string
		want          bool
	}{
		{"*", "host", true},
		{"*", "host.list.updated", true},
		{"host", "host", true},
		{"host", "host.changed", false},
		{"host.changed", "host.changed", true},
		{"host.changed", "host.changed.more", false},
		{"host.*", "host.changed", true},
		{"host.*", "host.disk.full", true},
		{"host.*", "host", false},
		{"host.*", "hostname.changed", false},
		{"host.list.*", "host.list.updated", true},
		{"host.list.*", "fleet.peers", false},
	} {
		if got := matchFilter(tt.filter, tt.topic); got != tt.want {
			t.Errorf("matchFilter(%q, %q) = %v, want %v", tt.filter, tt.topic, got, tt.want)
		}
	}
}

// TestWatch delivers the events a process's own code watches, as /ws
// subscribers get them: those its filters match, in order, until its
// context is done, or until it falls behind, never skipping one.
func TestWatch(t *testing.T) {
	ts := newTestServer(t, nil)
	func() {
		defer func() {
			if recover() == nil {
				t.Error("Watch with an invalid filter didn't panic")
			}
		}()
		ts.Watch(context.Background(), []string{"Not.Valid"})
	}()
	ctx, cancel := context.WithCancel(context.Background())
	events := ts.Watch(ctx, []string{"host.changed", "job.event"})
	for _, topic := range []string{"host.changed", "job.log", "host.list.updated", "job.event"} {
		publish(t, ts.Server, topic, map[string]string{"topic": topic})
	}
	for i, want := range []string{"host.changed", "job.event"} {
		ev := <-events
		if ev.Topic != want || ev.SubscriptionID != "" || ev.Time.IsZero() || string(ev.Data) != `{"topic":"`+want+`"}` {
			t.Errorf("event %d = %+v, want %s", i+1, ev, want)
		}
	}
	cancel()
	testutil.WaitFor(t, 5*time.Second, func() bool {
		select {
		case _, ok := <-events:
			return !ok
		default:
			return false
		}
	})

	// One that isn't read is closed once it falls behind, after the events
	// queued for it, in order, and publishing never blocks on it.
	behind := ts.Watch(context.Background(), []string{"load"})
	for n := range wsEventQueue + 10 {
		publish(t, ts.Server, "load", n)
	}
	got := 0
	for ev := range behind {
		if string(ev.Data) != fmt.Sprint(got) {
			t.Fatalf("event %d = %s", got+1, ev.Data)
		}
		got++
	}
	if got != wsEventQueue {
		t.Errorf("got %d events before the watch closed, want %d", got, wsEventQueue)
	}
	ts.bus.mu.Lock()
	defer ts.bus.mu.Unlock()
	if len(ts.bus.watchers) != 0 {
		t.Errorf("%d watchers left", len(ts.bus.watchers))
	}
}
