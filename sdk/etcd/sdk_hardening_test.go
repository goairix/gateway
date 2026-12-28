package etcd

import (
	"context"
	"crypto/tls"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goairix/gateway/sdk"
	"github.com/goairix/registry"
)

type stubSub struct {
	initial registry.Snapshot
	updates chan registry.Snapshot
}

func (s *stubSub) Initial() registry.Snapshot        { return s.initial }
func (s *stubSub) Updates() <-chan registry.Snapshot { return s.updates }
func (s *stubSub) Close()                            {}

type stubHandle struct {
	updateErr error
	updated   atomic.Int32
}

func (h *stubHandle) Update(context.Context, registry.Instance) error {
	h.updated.Add(1)
	return h.updateErr
}
func (h *stubHandle) Stop()                        {}
func (h *stubHandle) Revoke(context.Context) error { return nil }

type stubBackend struct {
	subCalls     atomic.Int32
	regCalls     atomic.Int32
	firstSub     *stubSub
	failLaterSub bool
	firstHandle  *stubHandle
}

func (b *stubBackend) Subscribe(_ context.Context, _ registry.Scope) (registry.Subscription, error) {
	if b.subCalls.Add(1) == 1 {
		return b.firstSub, nil
	}
	if b.failLaterSub {
		return nil, errors.New("etcd unreachable")
	}
	return b.firstSub, nil
}

func (b *stubBackend) Register(_ context.Context, _ registry.Instance, _ ...registry.RegisterOption) (registry.Registration, error) {
	if b.regCalls.Add(1) == 1 && b.firstHandle != nil {
		return b.firstHandle, nil
	}
	return &stubHandle{}, nil
}

func (b *stubBackend) Close() error { return nil }

func TestDiscoveryReconnectFailureKeepsCachedInstances(t *testing.T) {
	sub := &stubSub{
		initial: registry.Snapshot{
			Instances: []registry.Instance{
				{Scope: registry.Scope{Name: "orders"}, ID: "i1", Address: "10.0.0.1:8080", Weight: 1, Status: sdk.StatusUp},
			},
		},
		updates: make(chan registry.Snapshot),
	}
	b := &stubBackend{firstSub: sub, failLaterSub: true}
	r := newRegistry(b, defaultOptions())
	r.retryInitialBackoff = 10 * time.Millisecond
	r.retryMaxBackoff = 20 * time.Millisecond
	defer r.Close()

	set, err := r.GetInstances(context.Background(), "orders")
	if err != nil || len(set.All()) != 1 {
		t.Fatalf("initial GetInstances failed: %+v err=%v", set, err)
	}

	// Simulate watch channel closing and subsequent reconnect failing.
	close(sub.updates)
	deadline := time.Now().Add(time.Second)
	for b.subCalls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if b.subCalls.Load() < 2 {
		t.Fatal("expected reconnect attempt")
	}

	// Subsequent GetInstances must still return cached InstanceSet without error.
	set2, err := r.GetInstances(context.Background(), "orders")
	if err != nil || len(set2.All()) != 1 || set2.All()[0].ID != "i1" {
		t.Fatalf("reconnect failure broke cached GetInstances: set=%+v err=%v", set2, err)
	}
}

func TestRegisterValidatesStatusAndRecoversDeadHandle(t *testing.T) {
	deadHandle := &stubHandle{updateErr: context.Canceled}
	b := &stubBackend{firstHandle: deadHandle}
	r := newRegistry(b, defaultOptions())
	defer r.Close()

	// Invalid status must be rejected.
	if _, err := r.Register(context.Background(), sdk.ServiceInstance{Name: "svc", Host: "127.0.0.1", Port: 8080, Status: "bogus"}); err == nil {
		t.Fatal("expected error for invalid status in Register")
	}

	inst, err := r.Register(context.Background(), sdk.ServiceInstance{Name: "svc", ID: "id-1", Host: "127.0.0.1", Port: 8080})
	if err != nil {
		t.Fatalf("Register failed: %v", err)
	}
	if err := r.SetStatus(context.Background(), inst, "invalid"); err == nil {
		t.Fatal("expected error for invalid status in SetStatus")
	}

	// Update returns context.Canceled (owner lost) while caller ctx is alive -> must re-register cleanly.
	if err := r.SetStatus(context.Background(), inst, sdk.StatusDraining); err != nil {
		t.Fatalf("SetStatus failed to recover dead handle: %v", err)
	}
	if b.regCalls.Load() != 2 {
		t.Fatalf("expected re-registration call count 2, got %d", b.regCalls.Load())
	}
}

func TestWithTLSAndNilOptionSafety(t *testing.T) {
	o := defaultOptions()
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS13}
	for _, opt := range []Option{nil, WithTLS(tlsCfg)} {
		if opt != nil {
			opt(o)
		}
	}
	if o.tlsConfig == nil || o.tlsConfig.MinVersion != tls.VersionTLS13 || o.tlsConfig == tlsCfg {
		t.Fatalf("WithTLS did not clone config properly: %+v", o.tlsConfig)
	}
}
