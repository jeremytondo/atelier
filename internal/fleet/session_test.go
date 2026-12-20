package fleet

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
)

func TestSessionEventDoesNotEnterSharedInventory(t *testing.T) {
	for _, kind := range []string{"mac_test.run", "mac_test.start"} {
		var s Snapshot
		if eventChange(rpc.Event{Topic: job.Topic, Data: json.RawMessage(`{"job_kind":"` + kind + `","result":{"private":true}}`)}, nil)(&s) || s.LastEvent != nil {
			t.Fatal("private job escaped into fleet snapshot")
		}
	}
}

func TestToolsRecoveryRedactsSession(t *testing.T) {
	e := job.NewEngine(t.Context(), nil)
	e.Restrict("private.job", func(context.Context, json.RawMessage) bool { return false })
	s, err := e.Start("private.job", func(context.Context, *job.Job) (any, error) { return nil, nil })
	if err != nil {
		t.Fatal(err)
	}
	e.Wait()
	f := &manager{jobs: e}
	_, err = f.recover(t.Context(), Recover{JobID: s.JobID})
	if err == nil || strings.Contains(err.Error(), s.JobID) || strings.Contains(err.Error(), s.Kind) {
		t.Fatalf("unexpected refusal: %v", err)
	}
}
