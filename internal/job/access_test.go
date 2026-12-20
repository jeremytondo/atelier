package job

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jeremytondo/atelier/internal/rpc"
)

func TestPrivateJobControl(t *testing.T) {
	reg := rpc.New(func(context.Context, string) bool { return true })
	type principal struct{}
	owner := context.WithValue(t.Context(), principal{}, true)
	e := NewEngine(t.Context(), func(Event) {})
	Register(reg, e)
	e.Restrict("private", func(ctx context.Context, _ json.RawMessage) bool { return ctx.Value(principal{}) == true })
	s, err := e.Start("private", func(ctx context.Context, j *Job) (any, error) { <-ctx.Done(); return nil, ctx.Err() })
	if err != nil {
		t.Fatal(err)
	}
	params := json.RawMessage(`{"job_id":"` + s.JobID + `"}`)
	for _, name := range []string{"job.get", "job.wait", "job.cancel"} {
		if _, err := reg.Call(t.Context(), name, params); err == nil || rpc.AsError(err).Data.Code != rpc.CodeRefused {
			t.Fatalf("%s: %v", name, err)
		}
	}
	got, err := reg.Call(t.Context(), "job.list", json.RawMessage("{}"))
	if err != nil || string(got) != `{"jobs":[]}` {
		t.Fatalf("%s: %v", got, err)
	}
	if _, err := reg.Call(owner, "job.get", params); err != nil {
		t.Fatal(err)
	}
	checkWait := func(done bool) {
		t.Helper()
		p := json.RawMessage(`{"job_id":"` + s.JobID + `","timeout":"0s"}`)
		if _, err := reg.Call(t.Context(), "job.wait", p); err == nil || rpc.AsError(err).Data.Code != rpc.CodeRefused {
			t.Fatalf("private poll: %v", err)
		}
		raw, err := reg.Call(owner, "job.wait", p)
		var got Waited
		if err != nil || json.Unmarshal(raw, &got) != nil || got.JobID != s.JobID || got.Done != done || got.Snapshot.Done() != done {
			t.Fatalf("owner poll: %s %v", raw, err)
		}
	}
	checkWait(false)
	if _, err := reg.Call(owner, "job.cancel", params); err != nil {
		t.Fatal(err)
	}
	e.Wait()
	checkWait(true)
}

func TestPrivateJobIdleLog(t *testing.T) {
	events := make(chan Event, 8)
	e := NewEngine(t.Context(), func(ev Event) { events <- ev })
	e.Restrict("private", func(context.Context, json.RawMessage) bool { return false })
	release := make(chan struct{})
	private, err := e.Start("private", func(_ context.Context, j *Job) (any, error) { j.Logf("secret"); <-release; return nil, nil })
	if err != nil {
		t.Fatal(err)
	}
	defer func() { close(release); e.Wait() }()
	if ev := <-events; ev.Topic() != PrivateLogTopic {
		t.Fatal("expected private log")
	}
	_, err = e.Start("update", func(ctx context.Context, j *Job) (any, error) { return nil, j.WaitForIdle(ctx) })
	if err != nil {
		t.Fatal(err)
	}
	if ev := <-events; ev.Topic() != LogTopic || strings.Contains(ev.Line, private.JobID) || strings.Contains(ev.Line, private.Kind) {
		t.Fatalf("update exposed private job: %v", ev)
	}
}
