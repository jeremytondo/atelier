package osapi

import (
	"context"
	"testing"

	"github.com/jeremytondo/atelier/internal/integrations/bootc"
	"github.com/jeremytondo/atelier/internal/linux"
	"github.com/jeremytondo/atelier/internal/op"
	"github.com/jeremytondo/atelier/internal/rpc"
)

// statusOnly answers bootc status, and fails anything else.
type statusOnly struct{ t *testing.T }

func (r statusOnly) Run(_ context.Context, name string, args ...string) error {
	r.t.Errorf("%s %v ran", name, args)
	return nil
}

func (statusOnly) Output(context.Context, string, ...string) (string, error) {
	return `{"status":{}}`, nil
}

func TestClosedEngineFreesTheLock(t *testing.T) {
	e := op.NewEngine(context.Background(), nil)
	e.Wait()
	s := &service{ops: e, runner: func(*op.Op) bootc.Runner { return statusOnly{t} }}
	for range 2 {
		snap, err := s.start(context.Background(), "os.update", false, func(context.Context, linux.Machine) error {
			t.Error("the change ran on a closed engine")
			return nil
		})
		if rpc.AsError(err).Data.Code != rpc.CodeUnavailable {
			t.Fatalf("start = %+v, %v; want unavailable", snap, err)
		}
		if s.current != "" {
			t.Fatalf("current = %q after a closed engine refused the op", s.current)
		}
	}
}
