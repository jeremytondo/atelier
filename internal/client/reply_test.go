package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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
		{"empty error", `{"jsonrpc":"2.0","id":1,"error":{}}`, rpc.CodeUnavailable},
		{"missing message", `{"jsonrpc":"2.0","id":1,"error":{"code":-1}}`, rpc.CodeUnavailable},
		{"null code", `{"jsonrpc":"2.0","id":1,"error":{"code":null,"message":"no"}}`, rpc.CodeUnavailable},
	} {
		for _, transport := range []string{"http", "ws"} {
			t.Run(transport+"/"+tc.name, func(t *testing.T) {
				var calls atomic.Int32
				c := replyClient(t, func(w http.ResponseWriter, r *http.Request) {
					if transport == "http" {
						calls.Add(1)
						io.WriteString(w, tc.reply)
						return
					}
					conn, err := websocket.Accept(w, r, nil)
					if err != nil {
						t.Error(err)
						return
					}
					defer conn.CloseNow()
					ctx := r.Context()
					if _, _, err := conn.Read(ctx); err != nil {
						t.Error(err)
						return
					}
					calls.Add(1)
					if err := conn.Write(ctx, websocket.MessageText, []byte(tc.reply)); err != nil {
						t.Error(err)
						return
					}
					if tc.want == rpc.CodeUnavailable {
						conn.Write(ctx, websocket.MessageText, []byte(`{"jsonrpc":"2.0","id":1,`+result+`}`))
					}
				})
				var err error
				if transport == "http" {
					var got json.RawMessage
					got, err = c.Call(ctx(t), "fake.mutate", nil)
					if err == nil && string(got) != payload {
						t.Errorf("result = %s", got)
					}
				} else {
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

func TestRefusedBeforeRequestID(t *testing.T) {
	c := replyClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `{"jsonrpc":"2.0","id":null,"error":{"code":-32001,"message":"no","data":{"code":"refused"}}}`)
	})
	_, callErr := c.Call(ctx(t), "server.ping", nil)
	_, upgradeErr := c.Subscribe(ctx(t), []string{"*"})
	for _, err := range []error{callErr, upgradeErr} {
		var e *rpc.Error
		if !errors.As(err, &e) || e.Data.Code != rpc.CodeRefused || e.Message != "no" {
			t.Errorf("refusal = %v", err)
		}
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
			if tc.want == "" {
				if err != context.Canceled {
					t.Errorf("canceled call = %v", err)
				}
				return
			}
			var e *rpc.Error
			if !errors.As(err, &e) || e.Data.Code != tc.want || !strings.Contains(e.Message, "may have") {
				t.Errorf("got %v, want %s with uncertain outcome", err, tc.want)
			}
		})
	}
}

func TestSubscribeSkipsNotificationBeforeReply(t *testing.T) {
	c := replyClient(t, func(w http.ResponseWriter, r *http.Request) {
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
		for _, msg := range []string{
			`{"jsonrpc":"2\u002e0","method":"event","params":{"topic":"early"}}`,
			`{"jsonrpc":"2.0","id":1,"result":{"subscription_id":"sub_1"}}`,
			`{"jsonrpc":"2.0","method":"event","params":{"subscription_id":"sub_1","topic":"ready"}}`,
		} {
			if err := conn.Write(r.Context(), websocket.MessageText, []byte(msg)); err != nil {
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
			c := replyClient(t, func(w http.ResponseWriter, r *http.Request) {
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
				if err := conn.Write(r.Context(), tc.typ, []byte(tc.message)); err != nil {
					t.Error(err)
					return
				}
				// Skipping the invalid message would make Subscribe succeed.
				conn.Write(r.Context(), websocket.MessageText, []byte(valid))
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
