package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/coder/websocket"

	"github.com/jeremytondo/atelier/internal/rpc"
)

// Stream is an events.subscribe subscription on its own GET /ws connection.
type Stream struct {
	// SubscriptionID names the subscription in its events.
	SubscriptionID string
	conn           *websocket.Conn
	endpoint       string
}

// Subscribe connects to the server's /ws and subscribes to the topic
// filters. ctx bounds connecting and subscribing only; the stream lasts until
// Close, or until the server ends it.
func (c *Client) Subscribe(ctx context.Context, topics []string) (*Stream, error) {
	conn, resp, err := websocket.Dial(ctx, c.target.base+"/ws", &websocket.DialOptions{HTTPClient: c.http})
	if err != nil {
		if resp != nil {
			// The server refused the upgrade, and says why in the body.
			data, _ := io.ReadAll(resp.Body)
			if r, ok := decodeResponse(data, nil, resp.StatusCode); ok && r.Error != nil {
				return nil, r.Error
			}
			return nil, rpc.Errorf(rpc.CodeUnavailable, "%s refused the WebSocket upgrade with HTTP %d", c.target.Endpoint, resp.StatusCode)
		}
		return nil, c.unreachable(ctx, err)
	}
	conn.SetReadLimit(c.limit)
	s := &Stream{conn: conn, endpoint: c.target.Endpoint}
	id := c.id()
	params, _ := json.Marshal(struct {
		Topics []string `json:"topics"`
	}{topics})
	req, _ := json.Marshal(rpc.Request{JSONRPC: "2.0", ID: id, Method: "events.subscribe", Params: params})
	if err := conn.Write(ctx, websocket.MessageText, req); err != nil {
		conn.CloseNow()
		return nil, c.unreachable(ctx, err)
	}
	// The response comes before any event.
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			conn.CloseNow()
			if ctx.Err() != nil {
				return nil, c.unreachable(ctx, err)
			}
			if err := s.ended(err); !errors.Is(err, io.EOF) {
				return nil, err
			}
			return nil, rpc.Errorf(rpc.CodeUnavailable, "%s closed the connection before answering events.subscribe", c.target.Endpoint)
		}
		r, ok := decodeResponse(data, id, 0)
		if typ != websocket.MessageText || !ok {
			// A notification is not an answer. There are no other calls
			// outstanding on this dedicated connection.
			if typ == websocket.MessageText && isNotification(data) {
				continue
			}
			conn.CloseNow()
			return nil, c.invalidReply("WebSocket")
		}
		if r.Error != nil {
			conn.CloseNow()
			return nil, r.Error
		}
		var sub struct {
			SubscriptionID string `json:"subscription_id"`
		}
		if err := json.Unmarshal(r.Result, &sub); err != nil {
			s.Close()
			return nil, rpc.Errorf(rpc.CodeUnavailable, "%s answered events.subscribe with %s", c.target.Endpoint, r.Result)
		}
		s.SubscriptionID = sub.SubscriptionID
		return s, nil
	}
}

func isNotification(data []byte) bool {
	var fields map[string]json.RawMessage
	var method string
	return json.Unmarshal(data, &fields) == nil && string(fields["jsonrpc"]) == `"2.0"` &&
		fields["id"] == nil && fields["result"] == nil && fields["error"] == nil &&
		json.Unmarshal(fields["method"], &method) == nil && method != ""
}

// Next waits for the next event. It returns io.EOF when the server closes
// the stream normally, ctx's error when ctx is done, which also ends the
// stream, and an *rpc.Error with code unavailable for any other end, such as
// the server shutting down or dropping a client that fell behind.
func (s *Stream) Next(ctx context.Context) (rpc.Event, error) {
	for {
		_, data, err := s.conn.Read(ctx)
		if err != nil {
			if ctx.Err() != nil {
				// A read that never started leaves the connection open.
				s.conn.CloseNow()
				return rpc.Event{}, ctx.Err()
			}
			return rpc.Event{}, s.ended(err)
		}
		var msg rpc.EventNotification
		if json.Unmarshal(data, &msg) != nil || msg.Method != rpc.EventMethod {
			continue
		}
		return msg.Params, nil
	}
}

// ended describes why the stream ended.
func (s *Stream) ended(err error) error {
	var ce websocket.CloseError
	switch {
	case errors.As(err, &ce) && ce.Code == websocket.StatusNormalClosure:
		return io.EOF
	case errors.As(err, &ce):
		reason := ce.Reason
		if reason == "" {
			reason = fmt.Sprintf("close code %d", ce.Code)
		}
		return rpc.Errorf(rpc.CodeUnavailable, "%s closed the event stream: %s", s.endpoint, reason)
	default:
		return rpc.Errorf(rpc.CodeUnavailable, "lost the event stream from %s: %v", s.endpoint, err)
	}
}

// Close ends the stream.
func (s *Stream) Close() error {
	return s.conn.Close(websocket.StatusNormalClosure, "")
}

// CloseNow ends the stream without the closing handshake, so it can't wait
// on a server that stopped answering.
func (s *Stream) CloseNow() error {
	return s.conn.CloseNow()
}

// Ping pings the server over the stream and waits for its pong, until ctx
// is done. The pong is only read while a Next is waiting.
func (s *Stream) Ping(ctx context.Context) error {
	if err := s.conn.Ping(ctx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return s.ended(err)
	}
	return nil
}
