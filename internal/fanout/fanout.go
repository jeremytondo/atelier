// Package fanout runs a bounded number of calls at once.
package fanout

import (
	"context"
	"sync"
)

// Each runs f(ctx, 0) to f(ctx, n-1), limit at a time, and returns once
// all it started have. It starts no more once ctx is done or one fails,
// which cancels the rest, and returns the first failure, or ctx's error.
func Each(ctx context.Context, limit, n int, f func(ctx context.Context, i int) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sem := make(chan struct{}, max(limit, 1))
	var (
		wg    sync.WaitGroup
		once  sync.Once
		first error
	)
	for i := range n {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Go(func() {
			defer func() { <-sem }()
			if err := f(ctx, i); err != nil {
				once.Do(func() { first = err; cancel() })
			}
		})
	}
	wg.Wait()
	if first != nil {
		return first
	}
	return ctx.Err()
}
