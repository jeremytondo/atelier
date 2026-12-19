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
	"github.com/jeremytondo/atelier/internal/job"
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

// StartJob calls a method that starts a job of its own kind, and returns
// the job's job_id. It fails the test unless the job is returned running.
func StartJob(t testing.TB, c *client.Client, method, params string) string {
	t.Helper()
	res, e := Call(t, c, method, params)
	if e != nil {
		t.Fatalf("%s %s = %v", method, params, e)
	}
	var snap job.Snapshot
	if err := json.Unmarshal(res, &snap); err != nil || snap.JobID == "" || snap.State != job.Running || snap.Kind != method {
		t.Fatalf("%s returned %s, want a running job", method, res)
	}
	return snap.JobID
}

// Wait waits up to 5 seconds for job id to end and returns it, failing the
// test if it doesn't.
func Wait(t testing.TB, c *client.Client, id string) job.Snapshot {
	t.Helper()
	return WaitFor(t, c, id, 5*time.Second)
}

// WaitFor is Wait with an explicit deadline for longer jobs.
func WaitFor(t testing.TB, c *client.Client, id string, timeout time.Duration) job.Snapshot {
	t.Helper()
	params, err := json.Marshal(job.WaitParams{JobID: id, Timeout: new(timeout.String())})
	if err != nil {
		t.Fatal(err)
	}
	// Allow the server to return its last snapshot before the HTTP request expires.
	ctx, cancel := context.WithTimeout(t.Context(), timeout+5*time.Second)
	defer cancel()
	res, err := c.Call(ctx, "job.wait", params)
	if err != nil {
		t.Fatalf("job.wait: %v", err)
	}
	var w job.Waited
	if err := json.Unmarshal(res, &w); err != nil || !w.Done {
		t.Fatalf("job.wait = %s", res)
	}
	return w.Snapshot
}
