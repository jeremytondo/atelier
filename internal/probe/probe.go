// Package probe caches a capability's check, so the server asks a slow or
// external dependency only now and then.
package probe

import (
	"context"
	"sync"
	"time"
)

// Cached is a check whose answer is kept for TTL; calls meanwhile share
// one check. It's safe for concurrent use.
type Cached struct {
	// Check reports whether the dependency answers, within ctx.
	Check func(ctx context.Context) bool
	// TTL is how long an answer is kept.
	TTL time.Duration
	// Timeout bounds each check.
	Timeout time.Duration
	// Life is the server's lifetime, which bounds each check; an answer
	// found once it has ended isn't kept. It defaults to
	// context.Background.
	Life context.Context

	mu   sync.Mutex
	gen  uint64 // bumped by Reset, so a check that began before isn't kept
	at   time.Time
	live bool
	run  *run // the check in flight, if any
}

// run is a check in flight.
type run struct {
	done chan struct{} // closed once live is set
	live bool
}

// Live reports the dependency's last answer, checking again once TTL has
// passed.
func (c *Cached) Live() bool {
	c.mu.Lock()
	if !c.at.IsZero() && time.Since(c.at) < c.TTL {
		defer c.mu.Unlock()
		return c.live
	}
	if r := c.run; r != nil {
		c.mu.Unlock()
		<-r.done
		return r.live
	}
	r := &run{done: make(chan struct{})}
	c.run = r
	gen := c.gen
	c.mu.Unlock()

	life := c.Life
	if life == nil {
		life = context.Background()
	}
	finished := false
	defer func() {
		c.mu.Lock()
		if c.run == r {
			c.run = nil
		}
		// A check that panicked, began before a Reset, or that the
		// server's shutdown cut short says nothing.
		if finished && c.gen == gen && life.Err() == nil {
			c.at, c.live = time.Now(), r.live
		}
		c.mu.Unlock()
		close(r.done)
	}()
	ctx, cancel := context.WithTimeout(life, c.Timeout)
	defer cancel()
	r.live = c.Check(ctx)
	finished = true
	return r.live
}

// Reset forgets the last answer, and any check in flight, so the next call
// checks again.
func (c *Cached) Reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	c.at = time.Time{}
	c.run = nil
}
