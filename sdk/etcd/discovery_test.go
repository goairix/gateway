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

type testBackend struct {
	registry.Registrar
	subscribe func(context.Context, registry.Scope) (registry.Subscription, error)
}

func (b *testBackend) Subscribe(ctx context.Context, s registry.Scope) (registry.Subscription, error) {
	return b.subscribe(ctx, s)
}
func (*testBackend) Close() error { return nil }

type subscription struct {
	initial   registry.Snapshot
	updates   chan registry.Snapshot
	closed    chan struct{}
	closeOnce sync.Once
}

func (s *subscription) Initial() registry.Snapshot        { return s.initial }
func (s *subscription) Updates() <-chan registry.Snapshot { return s.updates }
func (s *subscription) Close()                            { s.closeOnce.Do(func() { close(s.closed) }) }

func testRegistry(t *testing.T, b backend) *Registry {
	t.Helper()
	opts := defaultOptions()
	opts.prefix = "/custom"
	r := newRegistry(b, opts)
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Error(err)
		}
	})
	return r
}

func TestSharedSubscriptionsAndPinnedCache(t *testing.T) {
	scope := registry.Scope{Namespace: "/custom", Protocol: registry.HTTP, Name: "orders"}
	instance := registry.Instance{Scope: scope, ID: "one", Address: "[::1]:80", Status: "down", Weight: 2, Version: "v2", Metadata: map[string]string{"env": "blue"}}
	subs := make(chan *subscription, 2)
	r := testRegistry(t, &testBackend{subscribe: func(_ context.Context, got registry.Scope) (registry.Subscription, error) {
		if got != scope {
			t.Errorf("scope = %+v", got)
		}
		s := &subscription{initial: registry.Snapshot{Instances: []registry.Instance{instance}}, updates: make(chan registry.Snapshot), closed: make(chan struct{})}
		subs <- s
		return s, nil
	}})
	ctx, cancel := context.WithCancel(t.Context())
	first, release, err := r.SubscribeInstances(ctx, "orders")
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	initial := <-subs
	if len(first.All()) != 0 {
		t.Fatal("down instance is selectable")
	}
	second, releaseSecond, err := r.SubscribeInstances(t.Context(), "orders")
	if err != nil || second != first {
		t.Fatal("subscribers did not share the live set", err)
	}
	release()
	release()
	select {
	case <-initial.closed:
		t.Fatal("closed shared subscription too soon")
	default:
	}
	for _, status := range []string{"up", "down", "", "up"} {
		inst := instance
		inst.Status = status
		initial.updates <- registry.Snapshot{Instances: []registry.Instance{inst}}
		awaitCondition(t, func() bool {
			host, port, ok, err := first.SelectEndpoint()
			if err != nil {
				t.Fatal(err)
			}
			if status == "down" {
				return !ok
			}
			return ok && host == "::1" && port == 80
		})
	}
	got := first.All()[0]
	if got.Name != "orders" || got.ID != "one" || got.Metadata["env"] != "blue" || got.Version != "v2" || got.Weight != 2 {
		t.Fatal(got)
	}
	initial.updates <- registry.Snapshot{Err: errors.New("offline")}
	initial.updates <- registry.Snapshot{Err: errors.New("still offline")}
	if len(first.All()) != 1 {
		t.Fatal("outage emptied the cache")
	}
	latest := instance
	latest.Status = "up"
	latest.Address = "[::1]:81"
	initial.updates <- registry.Snapshot{Instances: []registry.Instance{latest}, Err: errors.New("offline after update")}
	awaitCondition(t, func() bool { _, port, ok, _ := first.SelectEndpoint(); return ok && port == 81 })
	initial.updates <- registry.Snapshot{Instances: []registry.Instance{}, Err: errors.New("offline after removal")}
	awaitCondition(t, func() bool { return len(first.All()) == 0 })
	releaseSecond()
	select {
	case <-initial.closed:
	case <-time.After(time.Second):
		t.Fatal("last release did not close subscription")
	}
	third, releaseThird, err := r.SubscribeInstances(t.Context(), "orders")
	if err != nil || third == first {
		t.Fatal("new subscription reused released set", err)
	}
	pinned := <-subs
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			s, e := r.GetInstances(t.Context(), "orders")
			if e != nil || s != third {
				t.Error("did not reuse pinned set", e)
			}
		})
	}
	wg.Wait()
	releaseThird()
	inst := instance
	inst.Status = "up"
	pinned.updates <- registry.Snapshot{Instances: []registry.Instance{inst}}
	awaitCondition(t, func() bool { return len(third.All()) == 1 })
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-pinned.closed:
	default:
		t.Fatal("Close did not release pinned subscription")
	}
	if _, _, err := r.SubscribeInstances(t.Context(), "orders"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestInitialQueryFailureAndCancellation(t *testing.T) {
	dead := errors.New("unavailable")
	var count atomic.Int32
	blocked := make(chan struct{})
	r := testRegistry(t, &testBackend{subscribe: func(ctx context.Context, scope registry.Scope) (registry.Subscription, error) {
		if scope.Name == "slow" {
			close(blocked)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		if count.Add(1) == 1 {
			return nil, dead
		}
		return &subscription{closed: make(chan struct{})}, nil
	}})
	ctx, cancel := context.WithCancel(t.Context())
	pending := make(chan error, 1)
	go func() { _, _, err := r.SubscribeInstances(ctx, "slow"); pending <- err }()
	<-blocked
	for range 8 {
		if _, err := r.GetInstances(t.Context(), "orders"); !errors.Is(err, dead) {
			t.Fatal(err)
		}
	}
	if count.Load() != 1 {
		t.Fatal("failed pinned lookup was repeated")
	}
	cancel()
	if err := <-pending; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	awaitCondition(t, func() bool { _, err := r.GetInstances(t.Context(), "orders"); return err == nil })
}
func awaitCondition(t *testing.T, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for !f() {
		if time.Now().After(deadline) {
			t.Fatal("did not converge")
		}
		time.Sleep(time.Millisecond)
	}
}

var _ sdk.Registry = (*Registry)(nil)
var _ sdk.StatusUpdater = (*Registry)(nil)

func TestDiscoveryPropagatesStatusAndRegisteredAt(t *testing.T) {
	scope := registry.Scope{Namespace: "/custom", Protocol: registry.HTTP, Name: "orders"}
	regTime := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	upInst := registry.Instance{
		Scope:        scope,
		ID:           "up-1",
		Address:      "10.0.0.1:8080",
		Status:       sdk.StatusUp,
		Weight:       3,
		Version:      "v1",
		RegisteredAt: regTime,
	}
	drainingInst := registry.Instance{
		Scope:        scope,
		ID:           "drain-1",
		Address:      "10.0.0.2:8080",
		Status:       sdk.StatusDraining,
		Weight:       3,
		Version:      "v1",
		RegisteredAt: regTime,
	}
	r := testRegistry(t, &testBackend{subscribe: func(_ context.Context, _ registry.Scope) (registry.Subscription, error) {
		return &subscription{
			initial: registry.Snapshot{Instances: []registry.Instance{upInst, drainingInst}},
			updates: make(chan registry.Snapshot),
			closed:  make(chan struct{}),
		}, nil
	}})

	set, err := r.GetInstances(t.Context(), "orders")
	if err != nil {
		t.Fatal(err)
	}
	all := set.All()
	if len(all) != 1 {
		t.Fatalf("GetInstances len = %d, want 1 (draining filtered out): %+v", len(all), all)
	}
	if all[0].ID != "up-1" || all[0].Status != sdk.StatusUp || !all[0].RegisteredAt.Equal(regTime) {
		t.Fatalf("discovered instance = %+v, want status=%q registeredAt=%v", all[0], sdk.StatusUp, regTime)
	}
}

func TestDiscoveryLoopResubscribesOnChannelCloseAndExitsCleanly(t *testing.T) {
	scope := registry.Scope{Namespace: "/custom", Protocol: registry.HTTP, Name: "orders"}
	firstSub := &subscription{
		initial: registry.Snapshot{Instances: []registry.Instance{{
			Scope: scope, ID: "inst-1", Address: "10.0.0.1:8001", Status: sdk.StatusUp, Weight: 1,
		}}},
		updates: make(chan registry.Snapshot, 1),
		closed:  make(chan struct{}),
	}
	secondSub := &subscription{
		initial: registry.Snapshot{Instances: []registry.Instance{{
			Scope: scope, ID: "inst-1", Address: "10.0.0.1:8002", Status: sdk.StatusUp, Weight: 1,
		}}},
		updates: make(chan registry.Snapshot, 1),
		closed:  make(chan struct{}),
	}

	var calls atomic.Int32
	r := testRegistry(t, &testBackend{subscribe: func(_ context.Context, _ registry.Scope) (registry.Subscription, error) {
		if calls.Add(1) == 1 {
			return firstSub, nil
		}
		return secondSub, nil
	}})
	r.retryInitialBackoff = 15 * time.Millisecond
	r.retryMaxBackoff = 60 * time.Millisecond

	set, release, err := r.SubscribeInstances(t.Context(), "orders")
	if err != nil {
		t.Fatal(err)
	}

	// 首次推送一次更新后主动关闭 Updates 通道，验证自动关闭旧订阅并重建二次订阅。
	firstSub.updates <- registry.Snapshot{Instances: []registry.Instance{{
		Scope: scope, ID: "inst-1", Address: "10.0.0.1:8001", Status: sdk.StatusUp, Weight: 1, Version: "v1",
	}}}
	close(firstSub.updates)

	select {
	case <-firstSub.closed:
	case <-time.After(time.Second):
		t.Fatal("first subscription was not closed immediately after Updates channel closed")
	}

	awaitCondition(t, func() bool {
		if calls.Load() < 2 {
			return false
		}
		_, port, ok, _ := set.SelectEndpoint()
		return ok && port == 8002
	})

	// 二次订阅继续接收后续更新。
	secondSub.updates <- registry.Snapshot{Instances: []registry.Instance{{
		Scope: scope, ID: "inst-1", Address: "10.0.0.1:8003", Status: sdk.StatusUp, Weight: 1, Version: "v2",
	}}}
	awaitCondition(t, func() bool {
		_, port, ok, _ := set.SelectEndpoint()
		return ok && port == 8003
	})

	// 释放订阅取消 ctx 后，二次订阅关闭且 discoveryLoop 干净退出。
	release()
	select {
	case <-secondSub.closed:
	case <-time.After(time.Second):
		t.Fatal("second subscription was not closed on release")
	}
}
