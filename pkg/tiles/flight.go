package tiles

import (
	"context"
	"sync"
)

// flight collapses concurrent renders of the same cache key into one call.
// The shared render runs in its own goroutine so an aborted HTTP request
// cannot cancel or poison other callers waiting on the same tile.
type flight struct {
	mu sync.Mutex
	m  map[string]*flightCall
}

type flightCall struct {
	done chan struct{}
	val  Result
	err  error
}

func (f *flight) Do(ctx context.Context, key string, fn func() (Result, error)) (Result, error) {
	f.mu.Lock()
	if f.m == nil {
		f.m = make(map[string]*flightCall)
	}
	c, ok := f.m[key]
	if !ok {
		c = &flightCall{done: make(chan struct{})}
		f.m[key] = c
		f.mu.Unlock()
		go func() {
			defer func() {
				f.mu.Lock()
				delete(f.m, key)
				f.mu.Unlock()
				close(c.done)
			}()
			c.val, c.err = fn()
		}()
	} else {
		f.mu.Unlock()
	}

	select {
	case <-c.done:
		return c.val, c.err
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
}
