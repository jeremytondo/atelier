package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"sync"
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

// wsConn is one /ws connection. A reader loop dispatches each request in its
// own goroutine, and a single writer sends everything the connection says, so
// responses and, later, server-pushed notifications never interleave.
type wsConn struct {
	conn *websocket.Conn
	out  chan []byte
	// ctx ends with the connection, and cancel ends it. Nothing is sent
	// after.
	ctx    context.Context
	cancel context.CancelFunc
}

// send queues a message for the client, reporting false if the connection
// has ended. It's safe to call from any goroutine, during or after the
// connection.
func (c *wsConn) send(msg []byte) bool {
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

// writeLoop sends queued messages until the connection ends, ending it if a
// write fails.
func (c *wsConn) writeLoop() {
	for {
		select {
		case <-c.ctx.Done():
			return
		case msg := <-c.out:
			wctx, cancel := context.WithTimeout(c.ctx, wsWriteTimeout)
			err := c.conn.Write(wctx, websocket.MessageText, msg)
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
	call.WebSocket = true
	connCtx, cancelConn := context.WithCancel(context.WithoutCancel(r.Context()))
	defer cancelConn()
	// Calls get their own context, so shutdown can stop them before it
	// closes the connection.
	callCtx, cancelCalls := context.WithCancel(withCall(connCtx, call))
	defer cancelCalls()
	c := &wsConn{conn: conn, out: make(chan []byte, wsMaxCalls), ctx: connCtx, cancel: cancelConn}

	var loops sync.WaitGroup
	loops.Go(func() {
		select {
		case <-s.closing:
			cancelCalls()
			closeWithin(conn, hj.conn, websocket.StatusGoingAway, "the server is shutting down")
			cancelConn()
		case <-connCtx.Done():
		}
	})
	loops.Go(c.writeLoop)

	var calls sync.WaitGroup
	err = s.readLoop(callCtx, c, &calls)
	cancelConn()
	calls.Wait()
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

// readLoop reads requests until the connection ends, handling each with
// callCtx in its own goroutine, at most wsMaxCalls at once.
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
		select {
		case sem <- struct{}{}:
		case <-c.ctx.Done():
			return c.ctx.Err()
		}
		calls.Go(func() {
			defer func() { <-sem }()
			resp := s.reg.Handle(callCtx, data)
			if resp == nil {
				return
			}
			msg, err := json.Marshal(resp)
			if err != nil {
				return
			}
			c.send(msg)
		})
	}
}
