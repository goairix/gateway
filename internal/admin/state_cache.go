package admin

import (
	"context"
	"sync"
	"time"
)

// Each Console handler owns a single environment's immutable, encoded status response.
type stateCache struct {
	mu      sync.Mutex
	current *stateRead
}
type stateRead struct {
	ready   chan struct{}
	data    []byte
	err     error
	expires time.Time
}

func (c *stateCache) read(ctx context.Context, load func(context.Context) ([]byte, error)) ([]byte, error) {
	c.mu.Lock()
	r := c.current
	if r == nil || (!r.expires.IsZero() && !time.Now().Before(r.expires)) {
		r = &stateRead{ready: make(chan struct{})}
		c.current = r
		go func() {
			// One disconnected tab must not cancel a refresh shared by other tabs.
			bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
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
