package admin

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestStateCacheGeneration(t *testing.T) {
	var c stateCache
	var calls atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	load := func(context.Context) ([]byte, error) {
		n := calls.Add(1)
		if n == 1 {
			close(started)
			<-release
		}
		return []byte{byte(n)}, nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	old := make(chan error, 1)
	go func() { _, err := c.read(ctx, load); old <- err }()
	<-started
	previous := c.current
	cancel()
	if <-old != context.Canceled {
		t.Fatal("caller did not cancel")
	}
	c.invalidate()
	fresh, err := c.read(t.Context(), load)
	if err != nil || fresh[0] != 2 {
		t.Fatal(fresh, err)
	}
	close(release)
	<-previous.ready
	for range 8 {
		fresh, err = c.read(t.Context(), load)
		if err != nil || fresh[0] != 2 {
			t.Fatal("obsolete or uncached response", fresh, err)
		}
	}
}

func TestConcurrentStateReadsShareLoadUntilExpiry(t *testing.T) {
	var c stateCache
	var calls atomic.Int32
	release := make(chan struct{})
	load := func(context.Context) ([]byte, error) { calls.Add(1); <-release; return []byte("status"), nil }
	var group sync.WaitGroup
	for range 32 {
		group.Go(func() {
			data, err := c.read(t.Context(), load)
			if err != nil || string(data) != "status" {
				t.Error(data, err)
			}
		})
	}
	close(release)
	group.Wait()
	if n := calls.Load(); n != 1 {
		t.Fatalf("loaded %d times", n)
	}
	c.mu.Lock()
	c.current.expires = time.Now().Add(-time.Second)
	c.mu.Unlock()
	if _, err := c.read(t.Context(), load); err != nil || calls.Load() != 2 {
		t.Fatal("expired state was not refreshed", err)
	}
}
