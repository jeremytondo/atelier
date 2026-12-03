package probe

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestKeptForTTL(t *testing.T) {
	var calls atomic.Int32
	answer := false
	c := &Cached{TTL: time.Hour, Timeout: time.Second, Check: func(context.Context) bool {
		calls.Add(1)
		return answer
	}}
	for range 3 {
		if c.Live() {
			t.Fatal("Live() = true, want the check's false")
		}
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("checked %d times, want once", n)
	}
	// Once TTL has passed, it checks again.
	c.at = c.at.Add(-time.Hour)
	answer = true
	if !c.Live() || calls.Load() != 2 {
		t.Errorf("Live() after TTL didn't check again")
	}
}

func TestConcurrentCallsShareOneCheck(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	c := &Cached{TTL: time.Hour, Timeout: time.Minute, Check: func(context.Context) bool {
		calls.Add(1)
		<-release
		return true
	}}
	var wg sync.WaitGroup
	results := make([]bool, 10)
	for i := range results {
		wg.Go(func() { results[i] = c.Live() })
	}
	// Let every caller reach the check or wait on it, then release it.
	for calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(10 * time.Millisecond)
	close(release)
	wg.Wait()
	for i, live := range results {
		if !live {
			t.Errorf("caller %d got false", i)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("checked %d times, want once", n)
	}
}

// TestResetDuringCheck keeps a Reset: a check in flight when the
// dependency went away mustn't put back its stale answer.
func TestResetDuringCheck(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	c := &Cached{TTL: time.Hour, Timeout: time.Minute, Check: func(context.Context) bool {
		if calls.Add(1) == 1 {
			close(started)
			<-release
			return true
		}
		return false
	}}
	done := make(chan bool)
	go func() { done <- c.Live() }()
	<-started
	c.Reset()
	// A call after the Reset doesn't join the stale check.
	if c.Live() {
		t.Error("Live() after Reset = true, want a fresh check's false")
	}
	close(release)
	if !<-done {
		t.Error("the stale check's caller got false, want its own answer")
	}
	if c.Live() || calls.Load() != 2 {
		t.Errorf("the stale answer replaced the fresh one (%d checks)", calls.Load())
	}
}

func TestPanicKeepsNothing(t *testing.T) {
	c := &Cached{TTL: time.Hour, Timeout: time.Second, Check: func(context.Context) bool { panic("boom") }}
	func() {
		defer func() { recover() }()
		c.Live()
	}()
	c.Check = func(context.Context) bool { return true }
	if !c.Live() {
		t.Error("Live() after a panicking check = false, want a fresh check")
	}
}

func TestShutdownKeepsNothing(t *testing.T) {
	life, cancel := context.WithCancel(context.Background())
	c := &Cached{TTL: time.Hour, Timeout: time.Second, Life: life, Check: func(ctx context.Context) bool {
		cancel()
		<-ctx.Done()
		return false
	}}
	c.Live()
	if !c.at.IsZero() {
		t.Error("kept an answer the shutdown cut short")
	}
}
