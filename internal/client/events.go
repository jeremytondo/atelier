package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/coder/websocket"

	"github.com/jeremytondo/atelier/internal/rpc"
)

// SubscribeMethod opens the event stream used by Subscribe.
const SubscribeMethod = "events.subscribe"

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
	header := http.Header{}
	c.headers(header, rpc.APIMinRevision)
	conn, resp, err := websocket.Dial(ctx, c.target.base+"/ws", &websocket.DialOptions{HTTPClient: c.http, HTTPHeader: header})
	if err != nil {
		if resp != nil {
			// The server refused the upgrade, and says why in the body.
			data, _ := io.ReadAll(resp.Body)
			if r, ok := decodeEnvelope(data).response(nil, resp.StatusCode); ok && r.Error != nil {
				return nil, r.Error
			}
			return nil, rpc.Errorf(rpc.CodeUnavailable, "%s refused the WebSocket upgrade with HTTP %d", c.target.Endpoint, resp.StatusCode)
		}
		return nil, c.transportError(ctx, err, false)
	}
	conn.SetReadLimit(c.limit)
	s := &Stream{conn: conn, endpoint: c.target.Endpoint}
	id := c.id()
	params, _ := json.Marshal(struct {
		Topics []string `json:"topics"`
	}{topics})
	req, _ := json.Marshal(rpc.Request{JSONRPC: "2.0", ID: id, Method: SubscribeMethod, Params: params})
	if err := conn.Write(ctx, websocket.MessageText, req); err != nil {
		conn.CloseNow()
		return nil, c.transportError(ctx, err, false)
	}
	// Only events after the response belong to this subscription.
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			conn.CloseNow()
			if ctx.Err() != nil {
				return nil, c.transportError(ctx, err, true)
			}
			if err := s.ended(err); !errors.Is(err, io.EOF) {
				return nil, err
			}
			return nil, rpc.Errorf(rpc.CodeUnavailable, "%s closed the connection before answering events.subscribe", c.target.Endpoint)
		}
		fields := decodeEnvelope(data)
		if typ == websocket.MessageText && fields.isNotification() {
			continue
		}
		r, ok := fields.response(id, 0)
		if typ != websocket.MessageText || !ok {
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
			conn.CloseNow()
			return nil, rpc.Errorf(rpc.CodeUnavailable, "couldn't decode %s's events.subscribe result", c.target.Endpoint)
		}
		s.SubscriptionID = sub.SubscriptionID
		return s, nil
	}
}

func (fields envelope) isNotification() bool {
	var method string
	return fields["id"] == nil && fields["result"] == nil && fields["error"] == nil &&
		json.Unmarshal(fields["method"], &method) == nil && method != ""
}

// Next waits for the next event. It returns io.EOF when the server closes
// the stream normally, ctx's error when ctx is done, which also ends the
// stream, and an error carrying code unavailable for any other end, such as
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
		report := rpc.Errorf(rpc.CodeUnavailable, "%s closed the event stream: %s", s.endpoint, reason)
		if ce.Code == websocket.StatusGoingAway || ce.Code == websocket.StatusPolicyViolation && ce.Reason == rpc.SlowConsumerReason {
			return &ConnectionError{Err: report}
		}
		return report
	default:
		return connectionFailure(err, rpc.Errorf(rpc.CodeUnavailable, "lost the event stream from %s: %v", s.endpoint, err))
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

// Transfer opens the job-scoped control channel with the same identity
// constraints and transport as a normal RPC. It never carries file data.
func (c *Client) Transfer(ctx context.Context) (*websocket.Conn, error) {
	header := http.Header{}
	c.headers(header, rpc.APIMinRevision)
	conn, resp, err := websocket.Dial(ctx, c.target.base+"/transfer", &websocket.DialOptions{HTTPClient: c.http, HTTPHeader: header})
	if err != nil && resp != nil {
		switch resp.StatusCode {
		case http.StatusForbidden:
			return nil, rpc.NewError(rpc.CodeRefused, "transfer access refused")
		case http.StatusNotFound:
			return nil, rpc.NewError(rpc.CodeNotSupported, "transfer endpoint unavailable")
		}
	}
	return conn, err
}
