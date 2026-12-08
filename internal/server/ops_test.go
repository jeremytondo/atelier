package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/jeremytondo/atelier/internal/op"
	"github.com/jeremytondo/atelier/internal/rpc"
)

func TestOpEventsOverWebSocket(t *testing.T) {
	ts := newTestServer(t, nil)
	conn, _, err := wsDial(t, ts.socket, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	if r := wsCall(t, conn, `{"jsonrpc":"2.0","id":1,"method":"events.subscribe","params":{"topics":["op.*"]}}`); r.Error != nil {
		t.Fatal(r.Error)
	}
	snap, err := ts.Ops().Start("test.steps", func(ctx context.Context, o *op.Op) (any, error) {
		o.Log(op.Stdout, "Pulling manifest...")
		return map[string]string{"staged": "v0.9.3"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var got []string
	for len(got) < 2 {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var n rpc.EventNotification
		if err := json.Unmarshal(data, &n); err != nil || n.Method != rpc.EventMethod {
			t.Fatalf("not an event: %s", data)
		}
		got = append(got, n.Params.Topic+" "+string(n.Params.Data))
	}
	want := []string{
		`op.log {"op_id":"` + snap.OpID + `","kind":"log","op_kind":"test.steps","line_no":1,"stream":"stdout","line":"Pulling manifest..."}`,
		`op.event {"op_id":"` + snap.OpID + `","kind":"done","op_kind":"test.steps","state":"succeeded","result":{"staged":"v0.9.3"}}`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	conn.Close(websocket.StatusNormalClosure, "")
}

// TestChattyOpOverWebSocket checks a program that writes lines as fast as
// it can is paced, so a subscriber reading op.log keeps up, isn't dropped,
// and gets every line in order.
func TestChattyOpOverWebSocket(t *testing.T) {
	ts := newTestServer(t, nil)
	conn, _, err := wsDial(t, ts.socket, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	if r := wsCall(t, conn, `{"jsonrpc":"2.0","id":1,"method":"events.subscribe","params":{"topics":["op.log","op.event"]}}`); r.Error != nil {
		t.Fatal(r.Error)
	}
	const n = 2000
	if _, err := ts.Ops().Start("test.chatty", func(ctx context.Context, o *op.Op) (any, error) {
		return nil, o.Exec(ctx, "seq", "1", strconv.Itoa(n))
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	next := 1
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("after line %d: %v", next-1, err)
		}
		var ev struct {
			Params struct {
				Data op.Event `json:"data"`
			} `json:"params"`
		}
		if err := json.Unmarshal(data, &ev); err != nil {
			t.Fatal(err)
		}
		e := ev.Params.Data
		if e.Kind == op.EventDone {
			if e.State != op.Succeeded {
				t.Errorf("done = %+v", e)
			}
			break
		}
		if e.Kind != op.EventLog || e.Stream != op.Stdout {
			continue
		}
		if e.Line != strconv.Itoa(next) {
			t.Fatalf("line %q, want %d", e.Line, next)
		}
		next++
	}
	if next != n+1 {
		t.Errorf("got %d lines, want %d", next-1, n)
	}
}

func TestRequireLocal(t *testing.T) {
	local := Listener{Path: "/s", Admission: PeerCredentials}
	tailnet := Listener{Port: "8443", Admission: TailscaleOwner}
	for name, tt := range map[string]struct {
		ctx context.Context
		ok  bool
	}{
		"no call":     {context.Background(), false},
		"server.sock": {withCall(context.Background(), Call{Listener: local}), true},
		"tailnet":     {withCall(context.Background(), Call{Listener: tailnet}), false},
	} {
		err := RequireLocal(tt.ctx)
		if tt.ok != (err == nil) || err != nil && rpc.AsError(err).Data.Code != rpc.CodeRefused {
			t.Errorf("%s: RequireLocal = %v", name, err)
		}
	}
}

func TestShutdownCancelsOps(t *testing.T) {
	ts := newTestServer(t, nil)
	started := make(chan struct{})
	stopped := make(chan struct{})
	snap, err := ts.Ops().Start("test.block", func(ctx context.Context, o *op.Op) (any, error) {
		close(started)
		<-ctx.Done()
		time.Sleep(20 * time.Millisecond) // stopping takes a moment
		close(stopped)
		return nil, ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	// An op.wait in flight ends with unavailable when the server shuts down,
	// before the op stops. If the call hadn't reached the server yet, it
	// fails to connect instead.
	waited := make(chan []byte, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodPost, "http://atelier/rpc", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"op.wait","params":{"op_id":"`+snap.OpID+`","timeout":"1h"}}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := ts.socket.http.Do(req)
		if err != nil {
			waited <- nil
			return
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		waited <- data
	}()
	time.Sleep(100 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := ts.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown = %v", err)
	}
	// Shutdown waited for the job to stop.
	select {
	case <-stopped:
	default:
		t.Fatal("Shutdown returned before the op's job stopped")
	}
	s, err := ts.Ops().Get(snap.OpID, false)
	if err != nil || s.State != op.Canceled {
		t.Errorf("op after shutdown = %+v, %v", s, err)
	}
	select {
	case data := <-waited:
		if data != nil && !strings.Contains(string(data), `"code":"unavailable"`) {
			t.Errorf("op.wait during shutdown = %s", data)
		}
	case <-time.After(5 * time.Second):
		t.Error("op.wait didn't end with the server")
	}
}
