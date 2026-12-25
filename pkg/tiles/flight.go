package tiles

import (
	"context"
	"sync"
)

// flight collapses concurrent renders of the same cache key into one call.
// The shared context stays alive as long as at least one caller is still
// waiting, so one caller's abort cannot poison a peer, while abandoning a tile
// completely (for example during rapid zoom/pan) cancels the DB query right away.
type flight struct {
	mu sync.Mutex
	m  map[string]*flightCall
}

type flightCall struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	val     Result
	err     error
}

func (f *flight) Do(ctx context.Context, key string, fn func(context.Context) (Result, error)) (Result, error) {
	f.mu.Lock()
	if f.m == nil {
		f.m = make(map[string]*flightCall)
	}
	c, ok := f.m[key]
	if !ok {
		runCtx, cancel := context.WithCancel(context.Background())
		c = &flightCall{
			done:    make(chan struct{}),
			cancel:  cancel,
			waiters: 1,
		}
		f.m[key] = c
		f.mu.Unlock()
		go func() {
			defer func() {
				cancel()
				f.mu.Lock()
				if f.m[key] == c {
					delete(f.m, key)
				}
				f.mu.Unlock()
				close(c.done)
			}()
			c.val, c.err = fn(runCtx)
		}()
	} else {
		c.waiters++
		f.mu.Unlock()
	}

	select {
	case <-c.done:
		return c.val, c.err
	case <-ctx.Done():
		f.mu.Lock()
		c.waiters--
		if c.waiters == 0 {
			if f.m[key] == c {
				delete(f.m, key)
			}
			c.cancel()
		}
		f.mu.Unlock()
		return Result{}, ctx.Err()
	}
}

// DoDetached collapses concurrent calls on key like Do, but lets the shared
// work run to completion (bounded by fn's own timeout) even if individual
// callers cancel mid-flight. Used for whole-world pyramid builds so zooming
// between z=4 and z=3 does not discard and restart a sequential table scan.
func (f *flight) DoDetached(ctx context.Context, key string, fn func(context.Context) (Result, error)) (Result, error) {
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
				if f.m[key] == c {
					delete(f.m, key)
				}
				f.mu.Unlock()
				close(c.done)
			}()
			c.val, c.err = fn(context.Background())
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
