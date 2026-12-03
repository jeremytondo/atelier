// Package testclient calls a test server the way tests of its methods do,
// failing the test when a call can't be made at all. Only tests import it.
package testclient

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/op"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
)

// New returns a client of ts's server.sock, closed when the test ends.
func New(t testing.TB, ts *testserver.Server) *client.Client {
	t.Helper()
	target, err := client.Resolve(context.Background(), "unix://"+ts.Socket)
	if err != nil {
		t.Fatal(err)
	}
	c := client.New(target)
	t.Cleanup(c.Close)
	return c
}

// Call calls method with params, a JSON object or "", within 10 seconds,
// and returns its result or the API error it failed with. Any other failure
// fails the test.
func Call(t testing.TB, c *client.Client, method, params string) (json.RawMessage, *rpc.Error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := c.Call(ctx, method, json.RawMessage(params))
	if err != nil {
		var e *rpc.Error
		if !errors.As(err, &e) {
			t.Fatalf("%s: %v", method, err)
		}
		return nil, e
	}
	return res, nil
}

// StartOp calls a method that starts an op of its own kind, and returns
// the op's op_id. It fails the test unless the op is returned running.
func StartOp(t testing.TB, c *client.Client, method, params string) string {
	t.Helper()
	res, e := Call(t, c, method, params)
	if e != nil {
		t.Fatalf("%s %s = %v", method, params, e)
	}
	var snap op.Snapshot
	if err := json.Unmarshal(res, &snap); err != nil || snap.OpID == "" || snap.State != op.Running || snap.Kind != method {
		t.Fatalf("%s returned %s, want a running op", method, res)
	}
	return snap.OpID
}

// Wait waits up to 5 seconds for op id to end and returns it, failing the
// test if it doesn't.
func Wait(t testing.TB, c *client.Client, id string) op.Snapshot {
	t.Helper()
	res, e := Call(t, c, "op.wait", `{"op_id":"`+id+`","timeout":"5s"}`)
	if e != nil {
		t.Fatal(e)
	}
	var w op.Waited
	if err := json.Unmarshal(res, &w); err != nil || !w.Done {
		t.Fatalf("op.wait = %s", res)
	}
	return w.Snapshot
}
