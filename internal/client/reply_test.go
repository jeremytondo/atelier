package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/jeremytondo/atelier/internal/rpc"
)

func replyClient(t *testing.T, serve http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(serve)
	t.Cleanup(srv.Close)
	target, err := Resolve(t.Context(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	c := New(target)
	t.Cleanup(c.Close)
	return c
}

// subscriptionClient reads one events.subscribe request before sending
// the fixture's messages on its dedicated WebSocket.
func subscriptionClient(t *testing.T, send func(context.Context, *websocket.Conn)) *Client {
	t.Helper()
	return replyClient(t, func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		if _, _, err := conn.Read(r.Context()); err != nil {
			t.Error(err)
			return
		}
		send(r.Context(), conn)
	})
}

// Each client starts with ID 1. A second answer must not rescue a bad one
// on the dedicated subscription connection.
func TestReplies(t *testing.T) {
	const payload = `{"subscription_id":"sub_1", "id":2, "result":[{"id":3,"id":4,"text":"}]:,\"id\":1,\\{"},"a:b"]}`
	const result = `"result":` + payload
	const failure = `"error":{"code":-32001,"message":"no","data":{"code":"refused"}}`
	for _, tc := range []struct {
		name, reply string
		want        rpc.ErrorCode
	}{
		{"valid", `{"jsonrpc":"2.0","id":1,` + result + `,"extra":"\\\":{,}"}`, ""},
		{"duplicate id", `{"jsonrpc":"2.0","id":2,"id":1,` + result + `}`, rpc.CodeUnavailable},
		{"escaped duplicate id", `{"jsonrpc":"2.0","id":2,"\u0069d":1,` + result + `}`, rpc.CodeUnavailable},
		{"duplicate result", `{"jsonrpc":"2.0","id":1,"result":null,` + result + `}`, rpc.CodeUnavailable},
		{"escaped duplicate result", `{"jsonrpc":"2.0","id":1,"res\u0075lt":null,` + result + `}`, rpc.CodeUnavailable},
		{"duplicate version", `{"jsonrpc":"1.0","jsonrpc":"2.0","id":1,` + result + `}`, rpc.CodeUnavailable},
		{"trailing object", `{"jsonrpc":"2.0","id":1,` + result + `}{}`, rpc.CodeUnavailable},
		{"error", `{"jsonrpc":"2.0","id":1,` + failure + `}`, rpc.CodeRefused},
		{"protocol", `{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"bad","data":{"code":"bad_request"}}}`, rpc.CodeBadRequest},
		{"version", `{"jsonrpc":"1.0","id":1,` + result + `}`, rpc.CodeUnavailable},
		{"missing", `{"jsonrpc":"2.0",` + result + `}`, rpc.CodeUnavailable},
		{"wrong", `{"jsonrpc":"2.0","id":2,` + result + `}`, rpc.CodeUnavailable},
		{"string", `{"jsonrpc":"2.0","id":"1",` + result + `}`, rpc.CodeUnavailable},
		{"null", `{"jsonrpc":"2.0","id":null,` + result + `}`, rpc.CodeUnavailable},
		{"wrong error", `{"jsonrpc":"2.0","id":2,` + failure + `}`, rpc.CodeUnavailable},
		{"null application error", `{"jsonrpc":"2.0","id":null,` + failure + `}`, rpc.CodeUnavailable},
		{"both", `{"jsonrpc":"2.0","id":1,` + result + `,` + failure + `}`, rpc.CodeUnavailable},
		{"null error", `{"jsonrpc":"2.0","id":1,` + result + `,"error":null}`, rpc.CodeUnavailable},
		{"neither", `{"jsonrpc":"2.0","id":1}`, rpc.CodeUnavailable},
		{"request", `{"jsonrpc":"2.0","id":1,"method":"event",` + result + `}`, rpc.CodeUnavailable},
		{"repeated code", `{"jsonrpc":"2.0","id":1,"error":{"code":null,"code":-1,"message":"no"}}`, rpc.CodeUnavailable},
		{"escaped code", `{"jsonrpc":"2.0","id":null,"err\u006fr":{"code":-1,"c\u006fde":-32600,"message":"no"}}`, rpc.CodeUnavailable},
		{"repeated message", `{"jsonrpc":"2.0","id":1,"error":{"code":-1,"message":"a","message":"b"}}`, rpc.CodeUnavailable},
		{"repeated data code", `{"jsonrpc":"2.0","id":1,"error":{"code":-1,"message":"no","data":{"code":"refused","code":"timeout"}}}`, rpc.CodeUnavailable},
		{"escaped data field", `{"jsonrpc":"2.0","id":1,"error":{"code":-1,"message":"no","d\u0061ta":{"field":"a","fi\u0065ld":"b"}}}`, rpc.CodeUnavailable},
		{"repeated data extension", `{"jsonrpc":"2.0","id":1,"error":{"code":-1,"message":"no","data":{"extra":0,"extra":1}}}`, rpc.CodeUnavailable},
		{"unknown code", `{"jsonrpc":"2.0","id":1,"error":{"code":-1,"message":"no","data":{"code":"future","field":"title","extra":{"x":1,"x":2}}}}`, rpc.CodeInternal},
		{"optional data", `{"jsonrpc":"2.0","id":1,"error":{"code":-1,"message":"no","data":["detail"]}}`, rpc.CodeInternal},
		{"empty error", `{"jsonrpc":"2.0","id":1,"error":{}}`, rpc.CodeUnavailable},
		{"missing message", `{"jsonrpc":"2.0","id":1,"error":{"code":-1}}`, rpc.CodeUnavailable},
		{"null code", `{"jsonrpc":"2.0","id":1,"error":{"code":null,"message":"no"}}`, rpc.CodeUnavailable},
	} {
		for _, transport := range []string{"http", "ws"} {
			t.Run(transport+"/"+tc.name, func(t *testing.T) {
				var calls atomic.Int32
				var err error
				if transport == "http" {
					c := replyClient(t, func(w http.ResponseWriter, r *http.Request) {
						calls.Add(1)
						io.WriteString(w, tc.reply)
					})
					var got json.RawMessage
					got, err = c.Call(ctx(t), "fake.mutate", nil)
					if err == nil && string(got) != payload {
						t.Errorf("result = %s", got)
					}
				} else {
					c := subscriptionClient(t, func(ctx context.Context, conn *websocket.Conn) {
						calls.Add(1)
						if err := conn.Write(ctx, websocket.MessageText, []byte(tc.reply)); err != nil {
							t.Error(err)
							return
						}
						if tc.want == rpc.CodeUnavailable {
							conn.Write(ctx, websocket.MessageText, []byte(`{"jsonrpc":"2.0","id":1,`+result+`}`))
						}
					})
					var stream *Stream
					stream, err = c.Subscribe(ctx(t), []string{"*"})
					if stream != nil {
						stream.CloseNow()
						if stream.SubscriptionID != "sub_1" {
							t.Errorf("subscription = %q", stream.SubscriptionID)
						}
					}
				}
				if calls.Load() != 1 {
					t.Errorf("got %d calls, want one", calls.Load())
				}
				var failure *ConnectionError
				if errors.As(err, &failure) {
					t.Errorf("classified a reply as a disconnect: %v", err)
				}
				var e *rpc.Error
				if tc.want == "" {
					if err != nil {
						t.Error(err)
					}
				} else if !errors.As(err, &e) || e.Data.Code != tc.want {
					t.Errorf("got %v, want %s", err, tc.want)
				} else if tc.want == rpc.CodeUnavailable && !strings.Contains(e.Message, "may have") {
					t.Errorf("missing uncertainty: %v", e)
				}
			})
		}
	}
}

func TestOversizedReplyIsNotADisconnect(t *testing.T) {
	const reply = `{"jsonrpc":"2.0","id":1,"result":{"subscription_id":"sub_1"}}`
	httpClient := replyClient(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, reply)
	})
	wsClient := subscriptionClient(t, func(ctx context.Context, conn *websocket.Conn) {
		if err := conn.Write(ctx, websocket.MessageText, []byte(reply)); err != nil {
			t.Error(err)
		}
	})
	httpClient.SetReadLimit(int64(len(reply) - 1))
	wsClient.SetReadLimit(int64(len(reply) - 1))
	_, httpErr := httpClient.Call(ctx(t), "fake.mutate", nil)
	_, wsErr := wsClient.Subscribe(ctx(t), []string{"*"})
	for transport, err := range map[string]error{"HTTP": httpErr, "WebSocket": wsErr} {
		var failure *ConnectionError
		if err == nil || rpc.AsError(err).Data.Code != rpc.CodeUnavailable || errors.As(err, &failure) {
			t.Errorf("%s oversized reply = %T %v, want unavailable without a disconnect", transport, err, err)
		}
	}
}

func TestNullResultAndTruncatedReply(t *testing.T) {
	c := replyClient(t, func(w http.ResponseWriter, r *http.Request) {
		var req rpc.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if req.Method == "fake.mutate" {
			w.Header().Set("Content-Length", "1000")
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":null}`, req.ID)
	})
	if result, err := c.Call(ctx(t), "fake.read", nil); err != nil || string(result) != "null" {
		t.Errorf("null result = %s, %v", result, err)
	}
	if _, err := c.Call(ctx(t), "fake.mutate", nil); err == nil || !strings.Contains(err.Error(), "may have") {
		t.Errorf("truncated reply = %v", err)
	}
}

func TestErrorsBeforeRequestID(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   rpc.ErrorCode
	}{
		{http.StatusBadRequest, rpc.CodeBadRequest},
		{http.StatusRequestEntityTooLarge, rpc.CodeBadRequest},
		{http.StatusUnsupportedMediaType, rpc.CodeBadRequest},
		{http.StatusForbidden, rpc.CodeRefused},
		{http.StatusMisdirectedRequest, rpc.CodeRefused},
		{http.StatusServiceUnavailable, rpc.CodeUnavailable},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			want := rpc.NewError(tc.code, "before dispatch")
			c := replyClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				json.NewEncoder(w).Encode(rpc.Response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: want})
			})
			_, callErr := c.Call(ctx(t), "server.ping", nil)
			_, upgradeErr := c.Subscribe(ctx(t), []string{"*"})
			for _, err := range []error{callErr, upgradeErr} {
				var e *rpc.Error
				if !errors.As(err, &e) || *e != *want {
					t.Errorf("got %v, want %v", err, want)
				}
			}
		})
	}
}

func TestUnrelatedNullIDErrorLeavesMutationUncertain(t *testing.T) {
	for _, tc := range []struct {
		name           string
		status, number int
		code           rpc.ErrorCode
	}{
		{"application error", http.StatusBadGateway, -32004, rpc.CodeNotFound},
		{"wrong status", http.StatusBadGateway, -32001, rpc.CodeRefused},
		{"wrong pairing", http.StatusForbidden, -32003, rpc.CodeUnavailable},
		{"wrong number", http.StatusForbidden, -32004, rpc.CodeRefused},
		{"wrong readable code", http.StatusForbidden, -32001, rpc.CodeNotFound},
		{"conflicting protocol error", http.StatusBadRequest, -32600, rpc.CodeNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			c := replyClient(t, func(w http.ResponseWriter, r *http.Request) {
				var req rpc.Request
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Method != "fake.mutate" {
					t.Errorf("request = %v, %v", req, err)
					return
				}
				calls.Add(1)
				w.WriteHeader(tc.status)
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":null,"error":{"code":%d,"message":"unrelated","data":{"code":%q}}}`, tc.number, tc.code)
			})
			got, err := c.Call(ctx(t), "fake.mutate", nil)
			if calls.Load() != 1 {
				t.Errorf("got %d mutations, want one", calls.Load())
			}
			var e *rpc.Error
			if got != nil || !errors.As(err, &e) || e.Data.Code != rpc.CodeUnavailable || !strings.Contains(e.Message, "may have") {
				t.Errorf("got %s, %v, want uncertain outcome", got, err)
			}
		})
	}
}

func TestErrorDataKeysAreExact(t *testing.T) {
	c := replyClient(t, func(w http.ResponseWriter, r *http.Request) {
		var req rpc.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if req.Method == "fake.mutate" {
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"jsonrpc":"2.0","id":null,"error":{"code":-32001,"message":"no","data":{"CODE":"refused"}}}`)
			return
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-1,"message":"no","data":{"code":"future","field":"title","CODE":"refused","FIELD":"other"}}}`, req.ID)
	})
	if _, err := c.Call(ctx(t), "fake.mutate", nil); err == nil || !strings.Contains(err.Error(), "may have") {
		t.Errorf("trusted a case-folded admission error: %v", err)
	}
	_, err := c.Call(ctx(t), "fake.read", nil)
	var e *rpc.Error
	if !errors.As(err, &e) || e.Data.Code != rpc.CodeInternal || e.Data.Field != "title" {
		t.Errorf("got %v, want internal with field title", err)
	}
}

// The deadline wins the race with the writer's WroteRequest callback.
type deadlineAfterConn struct{}

func (deadlineAfterConn) RoundTrip(r *http.Request) (*http.Response, error) {
	defer r.Body.Close()
	if trace := httptrace.ContextClientTrace(r.Context()); trace != nil && trace.GotConn != nil {
		trace.GotConn(httptrace.GotConnInfo{})
	}
	return nil, context.DeadlineExceeded
}

func TestDeadlineBeforeWriteCallback(t *testing.T) {
	c := New(Target{base: "http://fake", Endpoint: "fake"})
	c.http.Transport = deadlineAfterConn{}
	_, err := c.Call(ctx(t), "fake.mutate", nil)
	var e *rpc.Error
	if !errors.As(err, &e) || e.Data.Code != rpc.CodeTimeout || !strings.Contains(e.Message, "may have") {
		t.Errorf("got %v, want timeout with uncertain outcome", err)
	}
}

func TestConcurrentCallsRejectSwappedIDs(t *testing.T) {
	ids := make(chan json.RawMessage)
	ctx := ctx(t)
	c := replyClient(t, func(w http.ResponseWriter, r *http.Request) {
		var req rpc.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		var other json.RawMessage
		select {
		case ids <- req.ID:
			other = <-ids
		case other = <-ids:
			ids <- req.ID
		case <-ctx.Done():
			t.Error("requests did not overlap")
			return
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":null}`, other)
	})
	done := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := c.Call(ctx, "fake.mutate", nil)
			done <- err
		}()
	}
	for range 2 {
		if err := <-done; err == nil || !strings.Contains(err.Error(), "may have") {
			t.Errorf("swapped response = %v", err)
		}
	}
}

func TestCancelBeforeMutation(t *testing.T) {
	c := replyClient(t, func(http.ResponseWriter, *http.Request) { t.Error("canceled mutation was sent") })
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := c.Call(ctx, "fake.mutate", nil)
	var lost *LostReply
	if !errors.Is(err, context.Canceled) || errors.As(err, &lost) {
		t.Fatalf("before connection: got %T %v, want cancellation without a lost reply", err, err)
	}
}

func TestLostMutationReply(t *testing.T) {
	for _, tc := range []struct {
		name string
		want rpc.ErrorCode
	}{
		{"EOF before headers", rpc.CodeUnavailable},
		{"timeout before headers", rpc.CodeTimeout},
		{"timeout during body", rpc.CodeTimeout},
		{"cancel after send", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
			defer cancel()
			var calls atomic.Int32
			c := replyClient(t, func(w http.ResponseWriter, r *http.Request) {
				var req rpc.Request
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Method != "fake.mutate" {
					t.Errorf("request = %v, %v", req, err)
					return
				}
				calls.Add(1)
				switch tc.name {
				case "EOF before headers":
					panic(http.ErrAbortHandler)
				case "timeout during body":
					io.WriteString(w, `{"jsonrpc":"2.0","id":`)
					w.(http.Flusher).Flush()
				case "cancel after send":
					cancel()
				}
				<-r.Context().Done()
			})
			_, err := c.Call(ctx, "fake.mutate", nil)
			if calls.Load() != 1 {
				t.Errorf("got %d mutations, want one", calls.Load())
			}
			var lost *LostReply
			if !errors.As(err, &lost) {
				t.Fatalf("after send: got %T %v, want LostReply", err, err)
			}
			if tc.want == "" {
				if !errors.Is(err, context.Canceled) || lost.Err != context.Canceled {
					t.Errorf("canceled call = %v", err)
				}
				return
			}
			var failure *ConnectionError
			if !errors.As(err, &failure) {
				t.Errorf("lost reply did not report a connection failure: %v", err)
			}
			var e *rpc.Error
			if !errors.As(err, &e) || e.Data.Code != tc.want || !strings.Contains(e.Message, "may have") {
				t.Errorf("got %v, want %s with uncertain outcome", err, tc.want)
			}
		})
	}
}

func TestSubscribeSkipsNotificationBeforeReply(t *testing.T) {
	c := subscriptionClient(t, func(ctx context.Context, conn *websocket.Conn) {
		for _, msg := range []string{
			`{"jsonrpc":"2\u002e0","method":"event","params":{"topic":"early"}}`,
			`{"jsonrpc":"2.0","id":1,"result":{"subscription_id":"sub_1"}}`,
			`{"jsonrpc":"2.0","method":"event","params":{"subscription_id":"sub_1","topic":"ready"}}`,
		} {
			if err := conn.Write(ctx, websocket.MessageText, []byte(msg)); err != nil {
				t.Error(err)
				return
			}
		}
	})
	stream, err := c.Subscribe(ctx(t), []string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.CloseNow()
	if stream.SubscriptionID != "sub_1" {
		t.Errorf("subscription = %q", stream.SubscriptionID)
	}
	if event, err := stream.Next(ctx(t)); err != nil || event.Topic != "ready" {
		t.Errorf("next event = %v, %v", event, err)
	}
}

func TestHTTPFailureCannotReturnAResult(t *testing.T) {
	for _, tc := range []struct {
		status int
		reply  string
		want   rpc.ErrorCode
	}{
		{http.StatusTemporaryRedirect, `{"jsonrpc":"2.0","id":1,"result":true}`, rpc.CodeUnavailable},
		{http.StatusBadGateway, `{"jsonrpc":"2.0","id":1,"result":null}`, rpc.CodeUnavailable},
		{http.StatusBadRequest, `{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"bad"}}`, rpc.CodeBadRequest},
		{http.StatusForbidden, `{"jsonrpc":"2.0","id":1,"error":{"code":-32001,"message":"no","data":{"code":"refused"}}}`, rpc.CodeRefused},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			c := replyClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.reply)
			})
			got, err := c.Call(ctx(t), "fake.mutate", nil)
			var e *rpc.Error
			if got != nil || !errors.As(err, &e) || e.Data.Code != tc.want {
				t.Errorf("got %s, %v, want %s", got, err, tc.want)
			}
		})
	}
}

func TestSubscribeRejectsInvalidMessages(t *testing.T) {
	const valid = `{"jsonrpc":"2.0","id":1,"result":{"subscription_id":"sub_1"}}`
	for _, tc := range []struct {
		name    string
		typ     websocket.MessageType
		message string
	}{
		{"binary reply", websocket.MessageBinary, valid},
		{"wrong version", websocket.MessageText, `{"jsonrpc":"1.0","method":"event"}`},
		{"empty method", websocket.MessageText, `{"jsonrpc":"2.0","method":""}`},
		{"explicit null id", websocket.MessageText, `{"jsonrpc":"2.0","id":null,"method":"event"}`},
		{"undecodable result", websocket.MessageText, `{"jsonrpc":"2.0","id":1,"result":"private payload"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := subscriptionClient(t, func(ctx context.Context, conn *websocket.Conn) {
				if err := conn.Write(ctx, tc.typ, []byte(tc.message)); err != nil {
					t.Error(err)
					return
				}
				// Skipping the invalid message would make Subscribe succeed.
				conn.Write(ctx, websocket.MessageText, []byte(valid))
			})
			stream, err := c.Subscribe(ctx(t), []string{"*"})
			if stream != nil {
				stream.CloseNow()
				t.Fatal("accepted an invalid subscription reply")
			}
			var e *rpc.Error
			if !errors.As(err, &e) || e.Data.Code != rpc.CodeUnavailable || strings.Contains(e.Message, "private payload") {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}
