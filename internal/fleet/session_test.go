package fleet

import (
	"encoding/json"
	"testing"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
)

func TestSessionEventDoesNotEnterSharedInventory(t *testing.T) {
	var s Snapshot
	if eventChange(rpc.Event{Topic: job.Topic, Data: json.RawMessage(`{"job_kind":"mac_test.run","result":{"private":true}}`)}, nil)(&s) || s.LastEvent != nil {
		t.Fatal("private job escaped into fleet snapshot")
	}
}
