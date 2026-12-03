package fanout_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/jeremytondo/atelier/internal/fanout"
)

func TestEachAll(t *testing.T) {
	var running, peak, done atomic.Int32
	release := make(chan struct{})
	go func() {
		for range 40 {
			release <- struct{}{}
		}
	}()
	err := fanout.Each(context.Background(), 3, 40, func(context.Context, int) error {
		n := running.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		<-release
		running.Add(-1)
		done.Add(1)
		return nil
	})
	if err != nil || done.Load() != 40 {
		t.Errorf("Each = %v after %d calls, want nil after 40", err, done.Load())
	}
	if p := peak.Load(); p > 3 {
		t.Errorf("%d calls ran at once, want at most 3", p)
	}
}

func TestEachFailure(t *testing.T) {
	boom := errors.New("boom")
	var started atomic.Int32
	err := fanout.Each(context.Background(), 2, 100, func(ctx context.Context, i int) error {
		started.Add(1)
		if i == 0 {
			return boom
		}
		<-ctx.Done()
		return ctx.Err()
	})
	if !errors.Is(err, boom) {
		t.Errorf("Each = %v, want the first failure", err)
	}
	if n := started.Load(); n > 3 {
		t.Errorf("started %d calls after a failure, want at most 3", n)
	}
}

func TestEachDone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var started atomic.Int32
	err := fanout.Each(ctx, 4, 10, func(context.Context, int) error { started.Add(1); return nil })
	if !errors.Is(err, context.Canceled) || started.Load() != 0 {
		t.Errorf("Each with ctx done = %v after %d calls, want Canceled after none", err, started.Load())
	}
}
