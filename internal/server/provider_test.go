package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil"
)

// fakeProvider is a provider on a /ws connection. It reads in the
// background: responses to its own calls go to resps, and the calls the
// server forwards to it go to reqs, for the test to answer.
type fakeProvider struct {
	t     *testing.T
	conn  *websocket.Conn
	resps chan rpc.Response
	reqs  chan rpc.Request
	done  chan struct{}
	id    int
}

func dialProvider(t *testing.T, c *client, header http.Header) *fakeProvider {
	t.Helper()
	conn, _, err := wsDial(t, c, header)
	if err != nil {
		t.Fatal(err)
	}
	p := &fakeProvider{t: t, conn: conn, resps: make(chan rpc.Response, 16), reqs: make(chan rpc.Request, 64), done: make(chan struct{})}
	t.Cleanup(p.close)
	go p.readLoop()
	return p
}

func (p *fakeProvider) readLoop() {
	defer close(p.done)
	for {
		_, data, err := p.conn.Read(context.Background())
		if err != nil {
			return
		}
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(data, &probe); err != nil {
			p.t.Errorf("provider got %q", data)
			return
		}
		if _, ok := probe["method"]; ok {
			var req rpc.Request
			if err := json.Unmarshal(data, &req); err != nil {
				p.t.Errorf("provider got request %q: %v", data, err)
				return
			}
			p.reqs <- req
			continue
		}
		var resp rpc.Response
		if err := json.Unmarshal(data, &resp); err != nil {
			p.t.Errorf("provider got response %q: %v", data, err)
			return
		}
		p.resps <- resp
	}
}

func (p *fakeProvider) close() {
	p.conn.Close(websocket.StatusNormalClosure, "")
	p.conn.CloseNow()
	<-p.done
}

func (p *fakeProvider) write(msg string) {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.conn.Write(ctx, websocket.MessageText, []byte(msg)); err != nil {
		p.t.Fatal(err)
	}
}

// call makes a call over the provider's own connection.
func (p *fakeProvider) call(method string, params any) rpc.Response {
	p.t.Helper()
	p.id++
	req, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": p.id, "method": method, "params": params})
	if err != nil {
		p.t.Fatal(err)
	}
	p.write(string(req))
	select {
	case r := <-p.resps:
		if string(r.ID) != fmt.Sprint(p.id) {
			p.t.Fatalf("response %s, want id %d", r.ID, p.id)
		}
		return r
	case <-time.After(5 * time.Second):
		p.t.Fatalf("timed out waiting for %s", method)
	}
	panic("unreachable")
}

// next returns the next call the server forwarded.
func (p *fakeProvider) next() rpc.Request {
	p.t.Helper()
	select {
	case r := <-p.reqs:
		return r
	case <-time.After(5 * time.Second):
		p.t.Fatal("timed out waiting for a forwarded call")
	}
	panic("unreachable")
}

// answer answers a forwarded call with a result or error object.
func (p *fakeProvider) answer(req rpc.Request, key, value string) {
	p.t.Helper()
	p.write(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,%q:%s}`, req.ID, key, value))
}

func (p *fakeProvider) register(params string) rpc.Response {
	p.t.Helper()
	return p.call("provider.register", json.RawMessage(params))
}

const macParams = `{"namespace":"mac","methods":[{
	"name":"mac.notify","summary":"Show a notification.","access":"admitted","safety":"mutating",
	"params_schema":{"type":"object","properties":{"title":{"type":"string"},"body":{"type":"string"},"opts":{"type":"object","properties":{"sound":{"type":"boolean"}}}},"required":["title"]},
	"result_schema":{"type":"object","properties":{"delivered":{"type":"boolean"}},"required":["delivered"]},
	"examples":[{"title":"Notify","params":{"title":"hi"},"result":{"delivered":true}}]
},{"name":"mac.space.focus","access":"admitted","safety":"read_only","result_schema":{"type":"object"}}]}`

func registerMac(t *testing.T, ts *testServer) *fakeProvider {
	t.Helper()
	p := dialProvider(t, ts.socket, nil)
	p.registerMac()
	return p
}

func (p *fakeProvider) registerMac() {
	p.t.Helper()
	got := result[Registered](p.t, p.register(macParams))
	if !got.Registered || got.Namespace != "mac" || !slices.Equal(got.Methods, []string{"mac.notify", "mac.space.focus"}) {
		p.t.Fatalf("provider.register = %+v", got)
	}
}

// asyncCall makes a POST /rpc call in the background. It's safe to use from
// any goroutine: a failure to call at all comes back as an internal error.
func asyncCall(c *client, method, params string, header http.Header) <-chan rpc.Response {
	out := make(chan rpc.Response, 1)
	go func() {
		fail := func(err error) {
			out <- rpc.Response{Error: rpc.NewError(rpc.CodeInternal, "test client: "+err.Error())}
		}
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, method, params)
		req, err := http.NewRequest(http.MethodPost, "http://"+c.host()+"/rpc", strings.NewReader(body))
		if err != nil {
			fail(err)
			return
		}
		for k, v := range header {
			req.Header[k] = v
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := c.http.Do(req)
		if err != nil {
			fail(err)
			return
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			fail(err)
			return
		}
		var r rpc.Response
		if err := json.Unmarshal(data, &r); err != nil {
			fail(fmt.Errorf("decoding %q: %w", data, err))
			return
		}
		out <- r
	}()
	return out
}

func wait(t *testing.T, ch <-chan rpc.Response) rpc.Response {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for a call")
	}
	panic("unreachable")
}

func wantCode(t *testing.T, what string, r rpc.Response, code rpc.ErrorCode) {
	t.Helper()
	if r.Error == nil || r.Error.Data.Code != code {
		t.Errorf("%s = %s %+v, want %s", what, r.Result, r.Error, code)
	}
}

// waiting counts the calls in flight or waiting for a namespace's provider,
// or is -1 if no provider has it.
func (s *Server) waiting(ns string) int {
	s.provMu.Lock()
	defer s.provMu.Unlock()
	if p := s.providers[ns]; p != nil {
		return len(p.admitted)
	}
	return -1
}

func catalogNames(t *testing.T, ts *testServer) []string {
	t.Helper()
	_, r := ts.serve.call(t, "help.all", struct{}{}, nil)
	var names []string
	for _, m := range result[rpc.Catalog](t, r).Methods {
		names = append(names, m.Name)
	}
	return names
}

func TestProviderParams(t *testing.T) {
	ts := newTestServer(t, nil)
	p := dialProvider(t, ts.socket, nil)
	if r := p.register(`{"namespace":"pad","methods":[{
		"name":"pad.save","access":"admitted","safety":"mutating","result_schema":{"type":"boolean"},"params_schema":{
			"type":"object","properties":{"name":{"type":"string","nullable":true},"count":{"type":"integer"}},
			"required":["name"]
		},
		"examples":[{"params":{"name":null}}]
	}]}`); r.Error != nil {
		t.Fatal(r.Error)
	}
	for params, field := range map[string]string{
		`{}`:                           "name",
		`{"name":"x","count":null}`:    "count",
		`{"name":"x","na\u006de":"y"}`: "name",
	} {
		select {
		case req := <-p.reqs:
			t.Fatalf("provider received invalid params %s", req.Params)
		case r := <-asyncCall(ts.socket, "pad.save", params, nil):
			if r.Error == nil || r.Error.Data.Code != rpc.CodeBadRequest || r.Error.Data.Field != field {
				t.Errorf("pad.save %s = %v, want bad_request at %s", params, r.Error, field)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for pad.save")
		}
	}

	call := asyncCall(ts.socket, "pad.save", `{"name":null}`, nil)
	req := p.next()
	if string(req.Params) != `{"name":null}` {
		t.Errorf("forwarded params = %s", req.Params)
	}
	p.answer(req, "result", `true`)
	if r := wait(t, call); r.Error != nil {
		t.Fatal(r.Error)
	}
}

func TestProviderForwarding(t *testing.T) {
	ts := newTestServer(t, nil)
	events := dialEvents(t, ts.socket, nil)
	events.subscribe("provider.*")
	p := registerMac(t, ts)

	if e := events.nextEvent(); e.Topic != "provider.registered" || !strings.Contains(string(e.Data), `"mac.notify"`) {
		t.Errorf("event = %s %s, want provider.registered", e.Topic, e.Data)
	}

	// The methods and capability are advertised everywhere.
	_, r := ts.serve.call(t, "server.status", struct{}{}, nil)
	if caps := result[Status](t, r).Capabilities; !slices.Contains(caps, "mac") {
		t.Errorf("capabilities = %v, want mac", caps)
	}
	if names := catalogNames(t, ts); !slices.Contains(names, "mac.notify") {
		t.Errorf("help.all = %v, want mac.notify", names)
	}
	_, r = ts.serve.call(t, "help.method", map[string]string{"method": "mac.notify"}, nil)
	doc := result[rpc.MethodDoc](t, r)
	if doc.Capability != "mac" || !doc.Available || doc.Safety != rpc.Mutating || doc.Params.AdditionalProperties != false || len(doc.Examples) != 1 {
		t.Errorf("help.method mac.notify = %+v", doc)
	}
	if opts := doc.Params.Properties["opts"]; opts == nil || opts.AdditionalProperties != false {
		t.Errorf("nested params object = %+v, want it closed", opts)
	}
	_, r = ts.serve.call(t, "help.method", map[string]string{"method": "mac.space.focus"}, nil)
	if doc := result[rpc.MethodDoc](t, r); doc.Summary == "" || doc.Params.Type != "object" || doc.Params.AdditionalProperties != false {
		t.Errorf("help.method mac.space.focus = %+v", doc)
	}
	for _, c := range []*client{ts.socket, ts.serve} {
		_, body := c.do(t, http.MethodGet, "/llms.txt", nil, nil)
		if !bytes.Contains(body, []byte("### mac.notify")) {
			t.Errorf("/llms.txt on %s lacks mac.notify", c.addr)
		}
	}

	// Calls from either listener reach the provider and get its answers.
	for name, tt := range map[string]struct {
		c      *client
		header http.Header
	}{
		"tailnet":     {ts.serve, nil},
		"server.sock": {ts.socket, nil},
	} {
		t.Run(name, func(t *testing.T) {
			call := asyncCall(tt.c, "mac.notify", `{"title":"ws1 build done","body":"All 42 tests passed"}`, tt.header)
			req := p.next()
			var id string
			if err := json.Unmarshal(req.ID, &id); err != nil || !strings.HasPrefix(id, "fwd_") || req.Method != "mac.notify" || req.JSONRPC != "2.0" {
				t.Errorf("forwarded %+v", req)
			}
			if !bytes.Equal(req.Params, []byte(`{"title":"ws1 build done","body":"All 42 tests passed"}`)) {
				t.Errorf("forwarded params %s", req.Params)
			}
			p.answer(req, "result", `{"delivered":true}`)
			if r := wait(t, call); r.Error != nil || string(r.Result) != `{"delivered":true}` {
				t.Errorf("mac.notify = %s %+v", r.Result, r.Error)
			}

			// An error passes through.
			call = asyncCall(tt.c, "mac.space.focus", `{}`, tt.header)
			req = p.next()
			p.answer(req, "error", `{"code":-32001,"message":"Spaces are off","data":{"code":"refused"}}`)
			r := wait(t, call)
			if r.Error == nil || r.Error.Code != -32001 || r.Error.Message != "Spaces are off" || r.Error.Data.Code != rpc.CodeRefused {
				t.Errorf("mac.space.focus = %+v, want the provider's refused", r.Error)
			}
		})
	}

	// Bad params never reach the provider.
	for _, params := range []string{`{"title":"x","extra":1}`, `{"body":"x"}`, `{"title":"x","opts":{"loud":true}}`} {
		_, r := ts.serve.call(t, "mac.notify", json.RawMessage(params), nil)
		wantCode(t, "mac.notify "+params, r, rpc.CodeBadRequest)
	}

	// Errors outside the protocol become internal errors.
	for name, answer := range map[string][2]string{
		"unknown code": {"error", `{"code":1,"message":"boom","data":{"code":"exploded"}}`},
		"no data":      {"error", `{"code":1,"message":"boom"}`},
		"not an error": {"error", `"boom"`},
	} {
		call := asyncCall(ts.socket, "mac.space.focus", `{}`, nil)
		p.answer(p.next(), answer[0], answer[1])
		wantCode(t, name, wait(t, call), rpc.CodeInternal)
	}
	call := asyncCall(ts.socket, "mac.space.focus", `{}`, nil)
	req := p.next()
	p.write(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":1,"error":{"code":1,"message":"x","data":{"code":"internal"}}}`, req.ID))
	wantCode(t, "result and error", wait(t, call), rpc.CodeInternal)
	call = asyncCall(ts.socket, "mac.space.focus", `{}`, nil)
	req = p.next()
	p.write(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{},"extra":1}`, req.ID))
	wantCode(t, "an unknown field", wait(t, call), rpc.CodeInternal)

	// Answers to no waiting call are ignored, and the provider can still
	// make calls of its own.
	p.write(`{"jsonrpc":"2.0","id":"fwd_999999","result":{}}`)
	p.write(`{"jsonrpc":"2.0","id":12,"result":{}}`)
	if r := p.call("server.ping", struct{}{}); !result[Pong](t, r).Pong {
		t.Errorf("server.ping from the provider = %+v", r)
	}
}

func TestProviderAmbiguousID(t *testing.T) {
	ts := newTestServer(t, nil)
	p := registerMac(t, ts)
	first := asyncCall(ts.socket, "mac.notify", `{"title":"first"}`, nil)
	a := p.next()
	second := asyncCall(ts.serve, "mac.notify", `{"title":"second"}`, nil)
	b := p.next()

	p.write(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"\u0069d":%s,"result":{"delivered":true,"private":1}}`, a.ID, b.ID))
	// An earlier duplicate must not hide a repeated ID.
	p.write(fmt.Sprintf(`{"jsonrpc":"2.0","result":null,"result":{},"id":%s,"id":%s}`, b.ID, a.ID))

	// A request in the other direction can even use a pending ID.
	p.write(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"method":"server.ping"}`, a.ID))
	if r := wait(t, p.resps); !bytes.Equal(r.ID, a.ID) || !result[Pong](t, r).Pong {
		t.Fatal("provider ping lost while calls were pending")
	}

	p.answer(b, "result", `{"delivered":false}`)
	p.answer(a, "result", `{"delivered":true}`)
	if r := wait(t, first); r.Error != nil || string(r.Result) != `{"delivered":true}` {
		t.Error("first mutation did not receive its own answer")
	}
	if r := wait(t, second); r.Error != nil || string(r.Result) != `{"delivered":false}` {
		t.Error("second mutation did not receive its own answer")
	}
}

func TestProviderMalformedReply(t *testing.T) {
	ts := newTestServer(t, nil)
	p := registerMac(t, ts)
	const failure = `"error":{"code":-32001,"message":"private","data":{"code":"refused","field":"private"}}`
	for name, fields := range map[string]string{
		"version":           `"jsonr\u0070c":"2.0","result":{"delivered":true}`,
		"result":            `"result":"private","res\u0075lt":{"delivered":true}`,
		"error":             `"err\u006fr":null,` + failure,
		"missing code":      `"error":{"message":"private","data":{"code":"refused"}}`,
		"missing message":   `"error":{"code":-32001,"data":{"code":"refused","field":"private"}}`,
		"null code":         `"error":{"code":null,"message":"private","data":{"code":"refused"}}`,
		"null message":      `"error":{"code":-32001,"message":null,"data":{"code":"refused"}}`,
		"miscased code":     `"error":{"CODE":-32001,"message":"private","data":{"code":"refused"}}`,
		"miscased message":  `"error":{"code":-32001,"Message":"private","data":{"code":"refused"}}`,
		"miscased hint":     `"error":{"code":-32001,"message":"private","data":{"Code":"refused"}}`,
		"duplicate code":    `"error":{"code":null,"c\u006fde":-32001,"message":"private","data":{"code":"refused"}}`,
		"duplicate message": `"error":{"code":-32001,"message":"a","message":"private","data":{"code":"refused"}}`,
		"duplicate data":    `"error":{"code":-32001,"message":"private","data":null,"data":{"code":"refused"}}`,
		"duplicate hint":    `"error":{"code":-32001,"message":"private","data":{"code":"internal","code":"refused"}}`,
		"duplicate field":   `"error":{"code":-32001,"message":"private","data":{"code":"refused","field":"a","fi\u0065ld":"private"}}`,
		"null field":        `"error":{"code":-32001,"message":"private","data":{"code":"refused","field":null}}`,
		"invalid field":     `"error":{"code":-32001,"message":"private","data":{"code":"refused","field":42}}`,
	} {
		t.Run(name, func(t *testing.T) {
			call := asyncCall(ts.socket, "mac.notify", `{"title":"x"}`, nil)
			req := p.next()
			p.write(fmt.Sprintf(`{"jsonrpc":"2.0",%s,"id":%s}`, fields, req.ID))
			// Dropping the identifiable bad answer would let this one succeed.
			p.answer(req, "result", `{"delivered":true}`)
			r := wait(t, call)
			if len(r.Result) != 0 || r.Error == nil || r.Error.Data.Code != rpc.CodeInternal ||
				r.Error.Data.Field != "" || strings.Contains(r.Error.Message, "private") || !strings.Contains(r.Error.Message, "may have") {
				t.Error("expected a redacted internal error warning that the change may have taken effect")
			}
		})
	}
	select {
	case <-p.reqs:
		t.Fatal("replayed a mutation")
	default:
	}
}

func TestProviderTimeout(t *testing.T) {
	ts := newTestServer(t, func(_ *Config, s *Server) {
		if s != nil {
			s.provLimits.timeout = 200 * time.Millisecond
		}
	})
	p := registerMac(t, ts)

	start := time.Now()
	call := asyncCall(ts.serve, "mac.space.focus", `{}`, nil)
	req := p.next()
	r := wait(t, call)
	wantCode(t, "unanswered call", r, rpc.CodeTimeout)
	if r.Error == nil || !strings.Contains(r.Error.Message, "at most 200ms") {
		t.Errorf("timeout error = %+v, want the server's bound", r.Error)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("timed out after %s", elapsed)
	}
	if ts.waiting("mac") != 0 {
		t.Errorf("waiting = %d after the timeout, want 0", ts.waiting("mac"))
	}

	// The late answer is dropped, and the next call works.
	p.answer(req, "result", `{}`)
	call = asyncCall(ts.serve, "mac.space.focus", `{}`, nil)
	p.answer(p.next(), "result", `{"focused":true}`)
	if r := wait(t, call); r.Error != nil || string(r.Result) != `{"focused":true}` {
		t.Errorf("mac.space.focus = %s %+v", r.Result, r.Error)
	}

	// A caller's earlier deadline isn't reported as the server's bound.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := ts.reg.Call(ctx, "mac.space.focus", json.RawMessage(`{}`))
	p.next()
	if e := rpc.AsError(err); e.Data.Code != rpc.CodeTimeout || strings.Contains(e.Message, "at most") {
		t.Errorf("forward past the caller's deadline = %+v", e)
	}

	call = asyncCall(ts.socket, "mac.notify", `{"title":"x"}`, nil)
	req = p.next()
	p.write(fmt.Sprintf(`{"jsonrpc":"2.0","id":"other","id":%s,"result":{"delivered":true}}`, req.ID))
	r = wait(t, call)
	if r.Error == nil || r.Error.Data.Code != rpc.CodeTimeout || !strings.Contains(r.Error.Message, "may have") {
		t.Error("an unanswered mutation should time out with an uncertain outcome")
	}
}

func TestProviderQueueFull(t *testing.T) {
	ts := newTestServer(t, func(_ *Config, s *Server) {
		if s != nil {
			s.provLimits.inFlight, s.provLimits.queue = 1, 1
		}
	})
	p := registerMac(t, ts)

	first := asyncCall(ts.serve, "mac.space.focus", `{}`, nil)
	req := p.next()
	second := asyncCall(ts.serve, "mac.space.focus", `{}`, nil)
	testutil.WaitFor(t, 5*time.Second, func() bool { return ts.waiting("mac") == 2 })
	wantCode(t, "a call past the queue", wait(t, asyncCall(ts.serve, "mac.space.focus", `{}`, nil)), rpc.CodeUnavailable)

	// The queued call goes once the first is answered.
	select {
	case r := <-p.reqs:
		t.Fatalf("forwarded %+v while the first was in flight", r)
	default:
	}
	p.answer(req, "result", `{"n":1}`)
	if r := wait(t, first); string(r.Result) != `{"n":1}` {
		t.Errorf("first = %s %+v", r.Result, r.Error)
	}
	p.answer(p.next(), "result", `{"n":2}`)
	if r := wait(t, second); string(r.Result) != `{"n":2}` {
		t.Errorf("second = %s %+v", r.Result, r.Error)
	}
}

func TestProviderDisconnect(t *testing.T) {
	ts := newTestServer(t, func(_ *Config, s *Server) {
		if s != nil {
			s.provLimits.inFlight = 1
		}
	})
	events := dialEvents(t, ts.socket, nil)
	events.subscribe("provider.unregistered")
	p := registerMac(t, ts)

	inFlight := asyncCall(ts.serve, "mac.notify", `{"title":"x"}`, nil)
	p.next()
	queued := asyncCall(ts.serve, "mac.notify", `{"title":"queued"}`, nil)
	testutil.WaitFor(t, 5*time.Second, func() bool { return ts.waiting("mac") == 2 })
	p.close()

	for call, sent := range map[<-chan rpc.Response]bool{inFlight: true, queued: false} {
		r := wait(t, call)
		wantCode(t, "disconnected provider", r, rpc.CodeUnavailable)
		if r.Error != nil && strings.Contains(r.Error.Message, "may have") != sent {
			t.Errorf("wrong uncertainty for sent=%t: %v", sent, r.Error)
		}
	}
	if e := events.nextEvent(); e.Topic != "provider.unregistered" || !strings.Contains(string(e.Data), `"reason":"disconnected"`) {
		t.Errorf("event = %s %s", e.Topic, e.Data)
	}
	if names := catalogNames(t, ts); slices.ContainsFunc(names, func(n string) bool { return strings.HasPrefix(n, "mac.") }) {
		t.Errorf("help.all still lists %v", names)
	}
	_, r := ts.serve.call(t, "server.status", struct{}{}, nil)
	if caps := result[Status](t, r).Capabilities; slices.Contains(caps, "mac") {
		t.Errorf("capabilities = %v after disconnecting", caps)
	}
	_, r = ts.serve.call(t, "mac.notify", map[string]string{"title": "x"}, nil)
	wantCode(t, "mac.notify after disconnecting", r, rpc.CodeNotFound)

	// Another connection may take the namespace now.
	p2 := registerMac(t, ts)
	call := asyncCall(ts.socket, "mac.space.focus", `{}`, nil)
	p2.answer(p2.next(), "result", `{}`)
	if r := wait(t, call); r.Error != nil {
		t.Errorf("mac.space.focus on the new provider = %+v", r.Error)
	}
}

func TestProviderUnregister(t *testing.T) {
	ts := newTestServer(t, nil)
	p := registerMac(t, ts)

	call := asyncCall(ts.socket, "mac.space.focus", `{}`, nil)
	p.next()
	wantCode(t, "unregistering another namespace", p.call("provider.unregister", UnregisterParams{Namespace: "linux"}), rpc.CodeNotFound)
	if r := p.call("provider.unregister", UnregisterParams{Namespace: "mac"}); !result[Unregistered](t, r).Unregistered {
		t.Errorf("provider.unregister = %+v", r)
	}
	wantCode(t, "a call waiting on the provider", wait(t, call), rpc.CodeUnavailable)
	if names := catalogNames(t, ts); slices.Contains(names, "mac.notify") {
		t.Errorf("help.all still lists mac.notify")
	}
	// A late answer on the same connection isn't taken for a request.
	p.write(`{"jsonrpc":"2.0","id":"fwd_1","result":{}}`)

	// The connection may register again.
	registered := p.register(macParams)
	result[Registered](t, registered)
}

func TestProviderRegisterRefusedOutsideLocalWS(t *testing.T) {
	ts := newTestServer(t, nil)

	p := dialProvider(t, ts.serve, nil)
	wantCode(t, "provider.register over the tailnet listener /ws", p.register(macParams), rpc.CodeRefused)
	wantCode(t, "provider.unregister over the tailnet listener /ws", p.call("provider.unregister", UnregisterParams{Namespace: "mac"}), rpc.CodeRefused)

	_, r := ts.serve.call(t, "provider.register", json.RawMessage(macParams), nil)
	wantCode(t, "provider.register over the tailnet listener POST /rpc", r, rpc.CodeRefused)
	_, r = ts.socket.call(t, "provider.register", json.RawMessage(macParams), nil)
	wantCode(t, "provider.register over server.sock POST /rpc", r, rpc.CodeNotSupported)

	if names := catalogNames(t, ts); slices.Contains(names, "mac.notify") {
		t.Errorf("help.all lists mac.notify after refused registrations")
	}
}

func TestProviderRegisterValidation(t *testing.T) {
	ts := newTestServer(t, func(_ *Config, s *Server) {
		if s != nil {
			s.AddCapability("gpu", func(context.Context) bool { return true })
		}
	})
	registerMac(t, ts)
	p := dialProvider(t, ts.socket, nil)

	offer := func(ns, name string) string {
		return fmt.Sprintf(`{"namespace":%q,"methods":[{"name":%q,"access":"admitted","safety":"read_only","result_schema":{"type":"object"}}]}`, ns, name)
	}
	method := func(fields string) string {
		return `{"namespace":"pad","methods":[{"name":"pad.do","access":"admitted","safety":"read_only","result_schema":{"type":"object"}` + fields + `}]}`
	}
	for name, tt := range map[string]struct {
		params string
		code   rpc.ErrorCode
		field  string
	}{
		"bad namespace":             {offer("Pad", "Pad.do"), rpc.CodeBadRequest, "namespace"},
		"dotted namespace":          {offer("pad.x", "pad.x.do"), rpc.CodeBadRequest, "namespace"},
		"no methods":                {`{"namespace":"pad","methods":[]}`, rpc.CodeBadRequest, "methods"},
		"unknown field":             {`{"namespace":"pad","methods":[],"x":1}`, rpc.CodeBadRequest, "x"},
		"short form":                {`{"namespace":"pad","methods":["pad.do"]}`, rpc.CodeBadRequest, "methods[0]"},
		"Mac validation":            {offer("mac_test", "mac_test.validate"), rpc.CodeRefused, "namespace"},
		"built in":                  {offer("fleet", "fleet.do"), rpc.CodeRefused, "namespace"},
		"provider":                  {offer("provider", "provider.register2"), rpc.CodeRefused, "namespace"},
		"capability":                {offer("gpu", "gpu.do"), rpc.CodeRefused, "namespace"},
		"another provider's":        {offer("mac", "mac.beep"), rpc.CodeRefused, "namespace"},
		"outside the namespace":     {offer("pad", "server.stop"), rpc.CodeBadRequest, "methods[0].name"},
		"bad method name":           {offer("pad", "pad.Do"), rpc.CodeBadRequest, "methods[0]"},
		"listed twice":              {`{"namespace":"pad","methods":[{"name":"pad.do","access":"admitted","safety":"read_only","result_schema":{"type":"object"}},{"name":"pad.do","access":"admitted","safety":"read_only","result_schema":{"type":"object"}}]}`, rpc.CodeBadRequest, "methods[1].name"},
		"no safety":                 {`{"namespace":"pad","methods":[{"name":"pad.do","access":"admitted","result_schema":{"type":"object"}}]}`, rpc.CodeBadRequest, "methods[0].safety"},
		"bad safety":                {`{"namespace":"pad","methods":[{"name":"pad.do","access":"admitted","safety":"maybe","result_schema":{"type":"object"}}]}`, rpc.CodeBadRequest, "methods[0].safety"},
		"params not an object":      {method(`,"params_schema":{"type":"string"}`), rpc.CodeBadRequest, "methods[0].params_schema"},
		"open params":               {method(`,"params_schema":{"type":"object","additionalProperties":{"type":"string"}}`), rpc.CodeBadRequest, "methods[0].params_schema"},
		"additionalProperties true": {method(`,"params_schema":{"type":"object","additionalProperties":true}`), rpc.CodeBadRequest, "methods[0].params_schema"},
		"unsupported keyword":       {method(`,"params_schema":{"type":"object","properties":{"n":{"type":"integer","multipleOf":2}}}`), rpc.CodeBadRequest, "methods[0].params_schema"},
		"camelCase property":        {method(`,"params_schema":{"type":"object","properties":{"fooBar":{"type":"string"}}}`), rpc.CodeBadRequest, "methods[0].params_schema"},
		"required not a property":   {method(`,"params_schema":{"type":"object","required":["x"]}`), rpc.CodeBadRequest, "methods[0].params_schema"},
		"example with typed null":   {method(`,"params_schema":{"type":"object","properties":{"count":{"type":"integer"}}},"examples":[{"params":{"count":null}}]`), rpc.CodeBadRequest, "methods[0]"},
		"example off schema":        {method(`,"examples":[{"params":{"x":1}}]`), rpc.CodeBadRequest, "methods[0]"},
		"example missing choice":    {method(`,"params_schema":{"type":"object","properties":{"a":{},"b":{}},"oneOf":[{"required":["a"]},{"required":["b"]}]},"examples":[{"params":{}}]`), rpc.CodeBadRequest, "methods[0]"},
		"example bad enum":          {method(`,"params_schema":{"type":"object","properties":{"s":{"type":"string","enum":["yes","no"]}}},"examples":[{"params":{"s":"maybe"}}]`), rpc.CodeBadRequest, "methods[0]"},
		"example below minimum":     {method(`,"params_schema":{"type":"object","properties":{"n":{"type":"integer","minimum":1}}},"examples":[{"params":{"n":0}}]`), rpc.CodeBadRequest, "methods[0]"},
	} {
		t.Run(name, func(t *testing.T) {
			r := p.register(tt.params)
			wantCode(t, "provider.register", r, tt.code)
			if r.Error != nil && tt.field != "" && r.Error.Data.Field != tt.field {
				t.Errorf("field = %q, want %q (%s)", r.Error.Data.Field, tt.field, r.Error.Message)
			}
		})
	}
	if names := catalogNames(t, ts); slices.ContainsFunc(names, func(n string) bool { return strings.HasPrefix(n, "pad.") }) {
		t.Errorf("failed registrations left %v", names)
	}

	// A failed registration leaves the connection an ordinary client, so a
	// request without a method is still an invalid request.
	p.write(`{"jsonrpc":"2.0","id":77}`)
	select {
	case r := <-p.resps:
		if r.Error == nil || r.Error.Code != -32600 {
			t.Errorf("a request without a method = %s %+v, want -32600", r.ID, r.Error)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no response to a request without a method")
	}

	// A params schema without properties is closed too, and an example may
	// leave out its params.
	result[Registered](t, p.register(method(`,"params_schema":{"type":"object"},"examples":[{"title":"No params"}]`)))
	_, r := ts.socket.call(t, "pad.do", map[string]int{"x": 1}, nil)
	wantCode(t, "pad.do with an unknown param", r, rpc.CodeBadRequest)
	select {
	case req := <-p.reqs:
		t.Errorf("forwarded %+v", req)
	default:
	}

	// A connection provides one namespace at a time.
	wantCode(t, "a second namespace", p.register(offer("pen", "pen.do")), rpc.CodeRefused)
}

// TestProviderConcurrentCalls checks many callers share a provider safely,
// each getting its own answer.
func TestProviderConcurrentCalls(t *testing.T) {
	ts := newTestServer(t, nil)
	p := registerMac(t, ts)

	// The provider echoes each call's title back.
	go func() {
		for {
			select {
			case req := <-p.reqs:
				var params struct {
					Title string `json:"title"`
				}
				json.Unmarshal(req.Params, &params)
				msg := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"delivered":true,"title":%q}}`, req.ID, params.Title)
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				p.conn.Write(ctx, websocket.MessageText, []byte(msg))
				cancel()
			case <-p.done:
				return
			}
		}
	}()
	// Clients without keep-alives, so no connection the transport dials
	// ahead of need is left idle for Shutdown to wait on.
	socket, serve := newClient("unix", ts.socket.addr), ts.serve
	socket.http.Transport.(*http.Transport).DisableKeepAlives = true
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Go(func() {
			c := socket
			var header http.Header
			if i%2 == 0 {
				c, header = serve, nil
			}
			title := fmt.Sprint("n", i)
			var r rpc.Response
			select {
			case r = <-asyncCall(c, "mac.notify", `{"title":"`+title+`"}`, header):
			case <-time.After(10 * time.Second):
				t.Errorf("call %d timed out", i)
				return
			}
			if r.Error != nil || string(r.Result) != `{"delivered":true,"title":"`+title+`"}` {
				t.Errorf("call %d = %s %+v", i, r.Result, r.Error)
			}
		})
	}
	wg.Wait()
}

// A registration reply can reach the provider before readLoop releases
// its slot. Run the loops on a private socket so we can join the registration
// goroutine before filling every slot with the provider's own calls.
func idleProvider(t *testing.T, ts *testServer) *fakeProvider {
	t.Helper()
	socket := ts.dir + "/burst.sock"
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var calls sync.WaitGroup
	done := make(chan struct{})
	srv := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		ctx, cancel := context.WithCancel(r.Context())
		c := &wsConn{
			conn: conn, ctx: ctx, cancel: cancel,
			out:     make(chan wsMessage, wsMaxCalls+wsEventQueue),
			dropped: make(chan struct{}),
		}
		var writer sync.WaitGroup
		writer.Go(func() { c.writeLoop(ts.Server) })
		ts.readLoop(withCall(ctx, Call{Listener: Listener{Admission: PeerCredentials}}), c, &calls)
		cancel()
		ts.dropProvider(c)
		calls.Wait()
		writer.Wait()
	})}
	go srv.Serve(listener)
	t.Cleanup(func() { srv.Close() })
	t.Cleanup(func() {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("provider connection did not close")
		}
	})
	p := dialProvider(t, newClient("unix", socket), nil)
	p.registerMac()
	calls.Wait()
	return p
}

// TestProviderOwnCallsDontBlockAnswers checks a provider with wsMaxCalls
// calls of its own in flight still has its answers to forwarded calls read:
// its excess requests fail with unavailable rather than stall the reader.
func TestProviderOwnCallsDontBlockAnswers(t *testing.T) {
	ts := newTestServer(t, nil)
	p := idleProvider(t, ts)

	// The provider calls its own method, so each call waits on its answer.
	for id := 1; id <= wsMaxCalls+1; id++ {
		p.write(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"mac.space.focus"}`, id))
	}
	var forwarded []rpc.Request
	for range wsMaxCalls {
		forwarded = append(forwarded, p.next())
	}
	got := map[string]rpc.Response{}
	r := wait(t, p.resps)
	got[string(r.ID)] = r
	wantCode(t, "the call past the limit", r, rpc.CodeUnavailable)
	if string(r.ID) != fmt.Sprint(wsMaxCalls+1) {
		t.Errorf("refused call %s, want %d", r.ID, wsMaxCalls+1)
	}
	for _, req := range forwarded {
		p.answer(req, "result", `{"ok":true}`)
	}
	for range wsMaxCalls {
		select {
		case r := <-p.resps:
			if r.Error != nil || string(r.Result) != `{"ok":true}` {
				t.Errorf("call %s = %s %+v", r.ID, r.Result, r.Error)
			}
			got[string(r.ID)] = r
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for the provider's own calls")
		}
	}
	if len(got) != wsMaxCalls+1 {
		t.Errorf("got responses for %d ids, want %d", len(got), wsMaxCalls+1)
	}
}

// TestProviderDisconnectDuringRegister checks a provider that disconnects
// while provider.register is past its check that the connection is open
// leaves nothing behind.
func TestProviderDisconnectDuringRegister(t *testing.T) {
	ts := newTestServer(t, nil)
	p := dialProvider(t, ts.socket, nil)

	// Holding capMu stops provider.register in namespaceFree, after its
	// check and with provMu held.
	ts.capMu.Lock()
	p.write(`{"jsonrpc":"2.0","id":1,"method":"provider.register","params":` + macParams + `}`)
	testutil.WaitFor(t, 5*time.Second, func() bool {
		if ts.provMu.TryLock() {
			ts.provMu.Unlock()
			return false
		}
		return true
	})
	p.close()
	// Give the server time to see the disconnect, so a cleanup that doesn't
	// wait for the registration would run, and miss it, before it ends.
	time.Sleep(100 * time.Millisecond)
	ts.capMu.Unlock()

	testutil.WaitFor(t, 5*time.Second, func() bool { return ts.waiting("mac") == -1 })
	if names := catalogNames(t, ts); slices.ContainsFunc(names, func(n string) bool { return strings.HasPrefix(n, "mac.") }) {
		t.Errorf("help.all lists %v after the provider disconnected", names)
	}
	_, r := ts.serve.call(t, "server.status", struct{}{}, nil)
	if caps := result[Status](t, r).Capabilities; slices.Contains(caps, "mac") {
		t.Errorf("capabilities = %v after the provider disconnected", caps)
	}
}

func TestProviderRequiresResultSchema(t *testing.T) {
	ts := newTestServer(t, nil)
	p := dialProvider(t, ts.socket, nil)
	for _, tt := range []struct{ fields, wantField string }{
		{"", "methods[1].result_schema"},
		{`,"result_schema":null`, "methods[1].result_schema"},
		{`,"result_schema":{}`, "methods[1].result_schema"},
		{`,"result_schema":{"type":"thing"}`, "methods[1].result_schema"},
		// A bad example in the second method must also reject the first.
		{`,"result_schema":{"type":"boolean"},"examples":[{"result":null}]`, "methods[1]"},
	} {
		params := `{"namespace":"pad","methods":[
			{"name":"pad.list","access":"admitted","safety":"read_only","result_schema":{"type":"array"}},
			{"name":"pad.save","access":"admitted","safety":"mutating"` + tt.fields + `}]}`
		r := p.register(params)
		if r.Error == nil || r.Error.Data.Code != rpc.CodeBadRequest || r.Error.Data.Field != tt.wantField {
			t.Fatalf("register with %q = %s, %v", tt.fields, r.Result, r.Error)
		}
		if names := catalogNames(t, ts); slices.Contains(names, "pad.list") || slices.Contains(names, "pad.save") {
			t.Fatalf("partial registration: %v", names)
		}
	}
	result[Registered](t, p.register(`{"namespace":"pad","methods":[{"name":"pad.save","access":"admitted","safety":"mutating","result_schema":{"type":"boolean"}}]}`))
}

// A result shown by help.method must pass exactly the same checks on the wire.
func TestProviderResultExamples(t *testing.T) {
	const optional = `{"type":"object","properties":{"n":{"type":"integer"}},"additionalProperties":false}`
	const requiredNullable = `{"type":"object","properties":{"n":{"type":"integer","nullable":true}},"required":["n"]}`
	for _, tt := range []struct {
		name, schema, reply string
		valid               bool
	}{
		{"optional omitted", optional, `{}`, true},
		{"optional integer", optional, `{"n":3}`, true},
		{"optional null", optional, `{"n":null}`, false},
		{"required nullable omitted", requiredNullable, `{}`, false},
		{"required nullable null", requiredNullable, `{"n":null}`, true},
		{"nullable result", `{"type":"integer","nullable":true}`, `null`, true},
		{"non-nullable result", `{"type":"integer"}`, `null`, false},
		{"extra key", optional, `{"private_key":"private_value"}`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ts := newTestServer(t, nil)
			p := dialProvider(t, ts.socket, nil)
			register := func(example string) rpc.Response {
				return p.register(`{"namespace":"pad","methods":[{"name":"pad.read","access":"admitted","safety":"read_only",
					"result_schema":` + tt.schema + `,"examples":[{` + example + `}]}]}`)
			}
			r := register(`"result":` + tt.reply)
			if tt.valid {
				result[Registered](t, r)
				_, doc := ts.socket.call(t, "help.method", map[string]string{"method": "pad.read"}, nil)
				examples := result[rpc.MethodDoc](t, doc).Examples
				if len(examples) != 1 || string(examples[0].Result) != tt.reply {
					t.Errorf("catalog examples = %+v, want result %s", examples, tt.reply)
				}
			} else {
				if r.Error == nil || r.Error.Data.Code != rpc.CodeBadRequest ||
					!strings.Contains(r.Error.Message, "result") || strings.Contains(r.Error.Message+r.Error.Data.Field, "private") {
					t.Fatalf("invalid result example: got %s, %v", r.Result, r.Error)
				}
				// Omit the example result so we can send the rejected value live.
				result[Registered](t, register(""))
			}
			for listener, c := range map[string]*client{"local": ts.socket, "peer": ts.serve} {
				t.Run(listener, func(t *testing.T) {
					call := asyncCall(c, "pad.read", `{}`, nil)
					p.answer(p.next(), "result", tt.reply)
					r := wait(t, call)
					if tt.valid {
						if r.Error != nil || string(r.Result) != tt.reply {
							t.Errorf("live result = %s, %v, want %s", r.Result, r.Error, tt.reply)
						}
					} else {
						want := rpc.NewError(rpc.CodeInternal, "pad.read: the provider result does not match result_schema")
						if len(r.Result) != 0 || r.Error == nil || *r.Error != *want {
							t.Errorf("invalid live result = %s, %v, want only %v", r.Result, r.Error, want)
						}
					}
				})
			}
		})
	}
}

func TestProviderAccess(t *testing.T) {
	ts := newTestServer(t, nil)
	p := dialProvider(t, ts.socket, nil)
	params := func(access string) string {
		return `{"namespace":"pad","methods":[
			{"name":"pad.open","safety":"mutating","access":"admitted","result_schema":{"type":"boolean"}},
			{"name":"pad.read","safety":"read_only","result_schema":{"type":"boolean"}` + access + `} ]}`
	}
	for _, access := range []string{"", `,"access":"public"`, `,"access":null`, `,"access":"local_only","access":"admitted"`} {
		r := p.register(params(access))
		wantCode(t, "invalid access", r, rpc.CodeBadRequest)
		if r.Error.Data.Field != "methods[1].access" || slices.Contains(catalogNames(t, ts), "pad.open") {
			t.Fatalf("invalid access: %v", r.Error)
		}
		if _, _, err := ParseProviderRegistration([]byte(params(access))); err == nil {
			t.Fatalf("offline parse accepted %q", access)
		}
	}
	for _, restricted := range []bool{true, false} {
		access := "admitted"
		if restricted {
			access = "local_only"
		}
		result[Registered](t, p.register(params(`,"access":"`+access+`"`)))
		for _, c := range []*client{ts.socket, ts.serve} {
			ws := dialProvider(t, c, nil)
			for _, viaWS := range []bool{false, true} {
				for _, name := range []string{"pad.open", "pad.read"} {
					query := map[string]string{"method": name}
					var r rpc.Response
					if viaWS {
						r = ws.call("help.method", query)
					} else {
						_, r = c.call(t, "help.method", query, nil)
					}
					doc := result[rpc.MethodDoc](t, r)
					deny := restricted && name == "pad.read" && c == ts.serve
					if doc.Available == deny || (doc.UnavailableReason == "local_only") != deny || (doc.Access == "local_only") != (restricted && name == "pad.read") {
						t.Fatalf("discovery = %+v", doc)
					}
					var answer <-chan rpc.Response
					if viaWS {
						ws.write(fmt.Sprintf(`{"jsonrpc":"2.0","id":88,"method":%q}`, name))
						answer = ws.resps
					} else {
						answer = asyncCall(c, name, "{}", nil)
					}
					if deny {
						select {
						case req := <-p.reqs:
							t.Fatalf("denied request forwarded: %s", req.Method)
						case r := <-answer:
							wantCode(t, name, r, rpc.CodeRefused)
						case <-time.After(5 * time.Second):
							t.Fatal("no refusal")
						}
					} else {
						req := p.next()
						if req.Method != name {
							t.Fatalf("forwarded %s instead of %s", req.Method, name)
						}
						p.answer(req, "result", "true")
						if !result[bool](t, wait(t, answer)) {
							t.Fatal("missing result")
						}
					}
				}
			}
		}
		p.close()
		testutil.WaitFor(t, 5*time.Second, func() bool { return ts.waiting("pad") == -1 })
		if restricted {
			p = dialProvider(t, ts.socket, nil)
		}
	}
}

func TestProvidedMethodRequiresAccess(t *testing.T) {
	for _, access := range []ProviderAccess{"", "public"} {
		pm := ProvidedMethod{Name: "mac.test", Safety: rpc.ReadOnly, Access: access, ResultSchema: json.RawMessage(`{"type":"object"}`)}
		_, err := providedMethod(pm, "methods[0]")
		if err == nil || rpc.AsError(err).Data.Code != rpc.CodeBadRequest || rpc.AsError(err).Data.Field != "methods[0].access" {
			t.Errorf("access %q: %v", access, err)
		}
	}
}
