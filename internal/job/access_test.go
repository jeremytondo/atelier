package job

import (
	"context"
	"encoding/json"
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
	if _, err := reg.Call(owner, "job.cancel", params); err != nil {
		t.Fatal(err)
	}
	e.Wait()
}
