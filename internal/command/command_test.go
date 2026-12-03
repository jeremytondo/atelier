package command

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/rpc"
)

// TestTimesOut reports a program that runs past its deadline as ctx's
// error, so it's a timeout, not an internal error, and promptly, even when
// a child it left behind holds its output open.
func TestTimesOut(t *testing.T) {
	for name, run := range map[string]func(ctx context.Context) error{
		"Output": func(ctx context.Context) error {
			_, err := Output(ctx, "sh", "-c", "sleep 10 & sleep 10")
			return err
		},
		"Run": func(ctx context.Context) error {
			var out bytesWriter
			return Streams{Stdout: &out, Stderr: &out}.Run(ctx, "sh", "-c", "sleep 10 & sleep 10")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			begin := time.Now()
			err := run(ctx)
			if !errors.Is(err, context.DeadlineExceeded) || rpc.AsError(err).Data.Code != rpc.CodeTimeout {
				t.Errorf("%s past its deadline = %v, want a timeout", name, err)
			}
			if took := time.Since(begin); took > 5*time.Second {
				t.Errorf("%s took %v after its deadline", name, took)
			}
		})
	}
}

// bytesWriter is a writer that isn't an *os.File, so exec copies into it
// and waits for the program's output to close.
type bytesWriter struct{ n int }

func (w *bytesWriter) Write(p []byte) (int, error) { w.n += len(p); return len(p), nil }
