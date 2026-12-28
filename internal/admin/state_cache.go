package admin

import (
	"context"
	"sync"
	"time"
)

// Each Console handler owns a single environment's immutable, encoded status response.
type stateCache struct {
	mu      sync.Mutex
	closed  bool
	current *stateRead
	baseCtx context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

func newStateCache() *stateCache {
	ctx, cancel := context.WithCancel(context.Background())
	return &stateCache{baseCtx: ctx, cancel: cancel}
}

type stateRead struct {
	ready   chan struct{}
	data    []byte
	err     error
	expires time.Time
}

func (c *stateCache) read(ctx context.Context, load func(context.Context) ([]byte, error)) ([]byte, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, context.Canceled
	}
	if c.baseCtx == nil {
		c.baseCtx, c.cancel = context.WithCancel(context.Background())
	}
	r := c.current
	if r == nil || (!r.expires.IsZero() && !time.Now().Before(r.expires)) {
		r = &stateRead{ready: make(chan struct{})}
		c.current = r
		parent := c.baseCtx
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			// One disconnected tab must not cancel a refresh shared by other tabs,
			// but Console shutdown cleanly cancels parent so store.Close() never races.
			bounded, cancel := context.WithTimeout(parent, 8*time.Second)
			defer cancel()
			data, err := load(bounded)
			c.mu.Lock()
			defer c.mu.Unlock()
			r.data, r.err = data, err
			r.expires = time.Now().Add(time.Second)
			close(r.ready)
		}()
	}
	c.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-r.ready:
		return r.data, r.err
	}
}

func (c *stateCache) invalidate() {
	c.mu.Lock()
	c.current = nil
	c.mu.Unlock()
}

func (c *stateCache) close(ctx context.Context) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.closed = true
	cancel := c.cancel
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	done := make(chan struct{})
	go func() {
		c.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}
