package etcd

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goairix/gateway/sdk"
	"github.com/goairix/registry"
)

type registerFunc func(context.Context, registry.Instance, ...registry.RegisterOption) (registry.Registration, error)

func (f registerFunc) Register(ctx context.Context, i registry.Instance, o ...registry.RegisterOption) (registry.Registration, error) {
	return f(ctx, i, o...)
}

type testRegistration struct {
	updates atomic.Int32
	stopped atomic.Bool
}

func (h *testRegistration) Update(_ context.Context, i registry.Instance) error {
	if h.stopped.Load() {
		return errors.New("use after stop")
	}
	h.updates.Add(1)
	return nil
}
func (h *testRegistration) Stop() { h.stopped.Store(true) }
func (h *testRegistration) Revoke(ctx context.Context) error {
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("revoke missing deadline")
	}
	h.Stop()
	return nil
}

func TestSDKSerializesOnlySameInstance(t *testing.T) {
	started := make(chan struct{})
	var slowCalls, fastCalls atomic.Int32
	h := &testRegistration{}
	r := testRegistry(t, &testBackend{Registrar: registerFunc(func(ctx context.Context, i registry.Instance, _ ...registry.RegisterOption) (registry.Registration, error) {
		if i.ID == "slow" {
			if slowCalls.Add(1) == 1 {
				close(started)
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}
		if fastCalls.Add(1) > 1 {
			return nil, errors.New("duplicate handle")
		}
		return h, nil
	})})
	slow := sdk.ServiceInstance{Name: "orders", ID: "slow", Host: "localhost", Port: 8080}
	pending := make(chan error, 1)
	go func() { _, err := r.Register(t.Context(), slow); pending <- err }()
	<-started
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if err := r.Deregister(ctx, slow); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	fast := slow
	fast.ID = "fast"
	var wg sync.WaitGroup
	for range 24 {
		wg.Go(func() {
			_, err := r.Register(t.Context(), fast)
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if fastCalls.Load() != 1 || h.updates.Load() != 0 {
		t.Fatalf("identical registrations created %d handles and sent %d updates", fastCalls.Load(), h.updates.Load())
	}
	if err := r.Deregister(t.Context(), fast); err != nil || !h.stopped.Load() {
		t.Fatal("did not stop fast handle", err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-pending; !errors.Is(err, context.Canceled) {
		t.Fatal("pending publish survived close", err)
	}
}

func TestSDKGeneratesIDAndDefaultWeight(t *testing.T) {
	var got registry.Instance
	r := testRegistry(t, &testBackend{Registrar: registerFunc(func(_ context.Context, i registry.Instance, o ...registry.RegisterOption) (registry.Registration, error) {
		got = i
		return &testRegistration{}, nil
	})})
	s := sdk.ServiceInstance{Name: "orders", Host: "::1", Port: 8080, Metadata: map[string]string{"env": "blue"}, Version: "v2"}
	instance, err := r.Register(t.Context(), s)
	if err != nil || instance.ID == "" || got.ID != instance.ID || got.Address != "[::1]:8080" || got.Weight != 1 || got.Version != "v2" || got.Protocol != registry.HTTP {
		t.Fatal(instance, got, err)
	}
	instance.Metadata["env"] = "red"
	if got.Metadata["env"] != "blue" {
		t.Fatal("caller mutated registered metadata")
	}
}

type failOnceRevoke struct {
	testRegistration
	revokes int
}

func (h *failOnceRevoke) Revoke(context.Context) error {
	h.Stop()
	h.revokes++
	if h.revokes == 1 {
		return context.DeadlineExceeded
	}
	return nil
}

func TestRetryAfterUnconfirmedRevoke(t *testing.T) {
	for _, registerAgain := range []bool{false, true} {
		old := &failOnceRevoke{}
		creates := 0
		r := testRegistry(t, &testBackend{Registrar: registerFunc(func(context.Context, registry.Instance, ...registry.RegisterOption) (registry.Registration, error) {
			creates++
			if creates == 1 {
				return old, nil
			}
			return &testRegistration{}, nil
		})})
		i := sdk.ServiceInstance{Name: "orders", ID: "one", Host: "localhost", Port: 80}
		if _, err := r.Register(t.Context(), i); err != nil {
			t.Fatal(err)
		}
		if err := r.Deregister(t.Context(), i); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		if registerAgain {
			if _, err := r.Register(t.Context(), i); err != nil || creates != 2 {
				t.Fatal(creates, err)
			}
		} else if err := r.Deregister(t.Context(), i); err != nil {
			t.Fatal(err)
		}
		if old.revokes != 2 {
			t.Fatal("lost handle awaiting revoke", old.revokes)
		}
	}
}

type uncertainUpdate struct{ testRegistration }

func (h *uncertainUpdate) Update(context.Context, registry.Instance) error {
	if h.updates.Add(1) == 1 {
		return context.DeadlineExceeded
	}
	return nil
}

func TestRepeatAfterUnconfirmedUpdate(t *testing.T) {
	h := &uncertainUpdate{}
	r := testRegistry(t, &testBackend{Registrar: registerFunc(func(context.Context, registry.Instance, ...registry.RegisterOption) (registry.Registration, error) {
		return h, nil
	})})
	i := sdk.ServiceInstance{Name: "orders", ID: "one", Host: "localhost", Port: 80}
	if _, err := r.Register(t.Context(), i); err != nil {
		t.Fatal(err)
	}
	changed := i
	changed.Port = 81
	if _, err := r.Register(t.Context(), changed); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if _, err := r.Register(t.Context(), i); err != nil || h.updates.Load() != 2 {
		t.Fatalf("old payload must be confirmed again after an ambiguous write: %v", err)
	}
}
