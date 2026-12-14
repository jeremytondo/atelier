package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/jeremytondo/atelier/internal/rpc"
)

const (
	// wsWriteTimeout bounds how long one message may take to reach a client.
	wsWriteTimeout = 10 * time.Second
	// wsCloseWait bounds how long a client has to answer a close before the
	// connection is dropped.
	wsCloseWait = time.Second
	// wsMaxCalls bounds the calls one connection may have in flight. A client
	// that sends more waits, so one that floods calls or stops reading gets
	// backpressure rather than goroutines.
	wsMaxCalls = 16
)

type wsMessage struct {
	data []byte
	// A pre-dispatch busy response contains no protected data. It must
	// reach the client even while all identity probes are occupied.
	busy bool
}

// wsConn is one /ws connection. A reader loop dispatches each request in its
// own goroutine, and a single writer sends everything the connection says, so
// responses and event notifications never interleave and leave in the order
// they were queued.
type wsConn struct {
	conn *websocket.Conn
	// out queues responses, which wait for room, and events, which don't.
	out chan wsMessage
	// dropped is closed, by drop, when the bus drops the connection for
	// falling behind on events.
	dropped  chan struct{}
	dropOnce sync.Once
	// ctx ends with the connection, and cancel ends it. Nothing is sent
	// after.
	ctx    context.Context
	cancel context.CancelFunc
	// provider is set once the connection registers as a provider. After it
	// unregisters it stays set, closed, so a late answer to a forwarded call
	// is dropped rather than taken for a request.
	provider atomic.Pointer[provider]
}

// drop asks the connection to end for falling behind on events.
func (c *wsConn) drop() {
	c.dropOnce.Do(func() { close(c.dropped) })
}

// wsCallState is what a call over /ws knows about its connection.
type wsCallState struct {
	conn *wsConn
	// subscribed is the subscription events.subscribe made, which starts
	// as its response is queued.
	subscribed *subscription
}

type wsCallKey struct{}

func wsCallFromContext(ctx context.Context) *wsCallState {
	wc, _ := ctx.Value(wsCallKey{}).(*wsCallState)
	return wc
}

// WithoutWS is ctx without the GET /ws connection its call came over, if
// any, keeping the caller (see CallFromContext), its deadline and values.
// A method that calls another for its caller, as fleet.call does for this
// machine, passes it, so the method called acts as it would over POST /rpc:
// events.subscribe and provider.register refuse it rather than subscribe
// or register the caller's connection.
func WithoutWS(ctx context.Context) context.Context {
	return context.WithValue(ctx, wsCallKey{}, nil)
}

// send queues a message for the client, reporting false if the connection
// has ended. It's safe to call from any goroutine, during or after the
// connection.
func (c *wsConn) send(msg []byte) bool {
	return c.enqueue(wsMessage{data: msg})
}

func (c *wsConn) enqueue(msg wsMessage) bool {
	select {
	case <-c.ctx.Done():
		return false
	default:
	}
	select {
	case c.out <- msg:
		return true
	case <-c.ctx.Done():
		return false
	}
}

// trySend queues a message for the client if there's room, without waiting.
// It reports false only if the queue is full; a message for a connection that
// has ended is discarded.
func (c *wsConn) trySend(msg []byte) bool {
	if c.ctx.Err() != nil {
		return true
	}
	select {
	case c.out <- wsMessage{data: msg}:
		return true
	default:
		return false
	}
}

// writeLoop sends queued messages until the connection ends, ending it if a
// write fails.
func (c *wsConn) writeLoop(s *Server) {
	for {
		select {
		case <-c.ctx.Done():
			return
		case msg := <-c.out:
			if !msg.busy {
				if _, denied := s.recheckTailnet(c.ctx, true); denied != nil {
					c.cancel()
					return
				}
			}
			wctx, cancel := context.WithTimeout(c.ctx, wsWriteTimeout)
			err := c.conn.Write(wctx, websocket.MessageText, msg.data)
			cancel()
			if err != nil {
				c.cancel()
				return
			}
		}
	}
}

// hijackRecorder keeps the connection websocket.Accept hijacks, so a close
// handshake a client won't answer can be cut short.
type hijackRecorder struct {
	http.ResponseWriter
	conn net.Conn
}

func (h *hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, brw, err := http.NewResponseController(h.ResponseWriter).Hijack()
	h.conn = conn
	return conn, brw, err
}

// closeWithin closes conn with a close handshake, dropping the underlying
// connection if the client hasn't answered within wsCloseWait.
func closeWithin(conn *websocket.Conn, raw net.Conn, code websocket.StatusCode, reason string) {
	done := make(chan struct{})
	go func() {
		conn.Close(code, reason)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(wsCloseWait):
		raw.Close() // fails whatever the handshake waits on
		<-done
	}
}

// handleWS serves JSON-RPC over a WebSocket: each text message is one
// request, and each response is one text message.
func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	if !s.trackWS() {
		writeError(w, http.StatusServiceUnavailable, rpc.NewError(rpc.CodeUnavailable, "the server is shutting down"))
		return
	}
	defer s.ws.Done()
	hj := &hijackRecorder{ResponseWriter: w}
	conn, err := websocket.Accept(hj, r, nil)
	if err != nil {
		return // Accept has answered the request.
	}
	conn.SetReadLimit(maxRequest)

	call, _ := CallFromContext(r.Context())
	connCtx, cancelConn := context.WithCancel(context.WithoutCancel(r.Context()))
	defer cancelConn()
	// Calls get their own context, so shutdown can stop them before it
	// closes the connection.
	callCtx, cancelCalls := context.WithCancel(connCtx)
	defer cancelCalls()
	c := &wsConn{
		conn:    conn,
		out:     make(chan wsMessage, wsMaxCalls+wsEventQueue),
		dropped: make(chan struct{}),
		ctx:     connCtx,
		cancel:  cancelConn,
	}

	var loops sync.WaitGroup
	loops.Go(func() {
		select {
		case <-s.closing:
			cancelCalls()
			closeWithin(conn, hj.conn, websocket.StatusGoingAway, "the server is shutting down")
			cancelConn()
		case <-c.dropped:
			if connCtx.Err() != nil {
				return
			}
			s.log.Warn("dropped a WebSocket client that fell behind on events", "listener", call.Listener.Endpoint())
			cancelCalls()
			closeWithin(conn, hj.conn, websocket.StatusPolicyViolation, rpc.SlowConsumerReason)
			cancelConn()
		case <-connCtx.Done():
		}
	})
	loops.Go(func() { c.writeLoop(s) })

	var calls sync.WaitGroup
	err = s.readLoop(callCtx, c, &calls)
	cancelConn()
	// Unregister at once, so calls waiting on this connection fail now.
	// A provider.register still running sees the connection has ended.
	s.dropProvider(c)
	calls.Wait()
	// No call is left to subscribe, so this removes every subscription.
	s.bus.removeConn(c)
	loops.Wait()

	switch status := websocket.CloseStatus(err); {
	case status != -1:
		// The client closed the connection, which the library answers.
	case errors.Is(err, errUnsupportedData):
		closeWithin(conn, hj.conn, websocket.StatusUnsupportedData, "send JSON-RPC requests as text messages")
	default:
		conn.CloseNow()
	}
}

// trackWS counts a WebSocket connection Shutdown waits for, unless the
// server is already shutting down.
func (s *Server) trackWS() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.closing:
		return false
	default:
		s.ws.Add(1)
		return true
	}
}

var errUnsupportedData = errors.New("binary message")

// busyResponse is the unavailable response to a request a provider's
// connection sent with wsMaxCalls of its calls in flight, or nil if it's a
// notification.
func busyResponse(data []byte) []byte {
	return errorResponse(data, rpc.Errorf(rpc.CodeUnavailable,
		"this connection has %d calls in flight, the most a provider may; retry once one finishes", wsMaxCalls))
}

func errorResponse(data []byte, e *rpc.Error) []byte {
	var req struct {
		ID json.RawMessage `json:"id"`
	}
	if json.Unmarshal(data, &req) != nil {
		req.ID = json.RawMessage("null")
	} else if req.ID == nil {
		return nil
	}
	msg, _ := json.Marshal(rpc.Response{JSONRPC: "2.0", ID: req.ID, Error: e})
	return msg
}

// readLoop reads requests until the connection ends, handling each with
// callCtx in its own goroutine, at most wsMaxCalls at once. A client with
// that many in flight waits, but a provider never does, as it must keep
// reading its answers to forwarded calls: its excess requests fail with
// unavailable instead.
func (s *Server) readLoop(callCtx context.Context, c *wsConn, calls *sync.WaitGroup) error {
	sem := make(chan struct{}, wsMaxCalls)
	for {
		typ, data, err := c.conn.Read(c.ctx)
		if err != nil {
			return err
		}
		if typ != websocket.MessageText {
			return errUnsupportedData
		}
		if p := c.provider.Load(); p != nil {
			if s.deliver(p, data) {
				continue
			}
			select {
			case sem <- struct{}{}:
			default:
				if msg := busyResponse(data); msg != nil {
					c.send(msg)
				}
				continue
			}
		} else {
			select {
			case sem <- struct{}{}:
			case <-c.ctx.Done():
				return c.ctx.Err()
			}
		}
		calls.Go(func() {
			defer func() { <-sem }()
			wc := &wsCallState{conn: c}
			ctx := context.WithValue(callCtx, wsCallKey{}, wc)
			if status, denied := s.recheckTailnet(ctx, false); denied != nil {
				if status == http.StatusServiceUnavailable {
					if msg := errorResponse(data, denied); msg != nil {
						c.enqueue(wsMessage{data: msg, busy: true})
					}
				} else {
					c.cancel()
				}
				return
			}
			resp := s.callerRegistry(ctx).Handle(ctx, data)
			var msg []byte
			if resp != nil {
				msg, _ = json.Marshal(resp)
			}
			switch {
			case wc.subscribed != nil:
				s.bus.activate(c, wc.subscribed, msg)
			case msg != nil:
				c.send(msg)
			}
		})
	}
}
