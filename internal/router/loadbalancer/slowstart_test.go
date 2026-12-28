package loadbalancer

import (
	"testing"
	"time"

	"github.com/goairix/gateway/internal/discovery"
)

func TestApplySlowStartLinearRampAndDefaultWeight(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	window := 60 * time.Second

	snap := discovery.ViewInstances([]discovery.ServiceInstance{
		{ID: "warm", Weight: 1, RegisteredAt: now.Add(-120 * time.Second).Format(time.RFC3339)},
		{ID: "brand-new", Weight: 1, RegisteredAt: now.Format(time.RFC3339)},
		{ID: "half-way", Weight: 1, RegisteredAt: now.Add(-30 * time.Second).Format(time.RFC3339Nano)},
		{ID: "no-timestamp", Weight: 2},
	})

	got := ApplySlowStart(snap, window, now)
	if got.Weight(0) != 100 {
		t.Fatalf("warm default-weight instance weight=%d, want 100", got.Weight(0))
	}
	if got.Weight(1) != 10 {
		t.Fatalf("brand-new default-weight instance weight=%d, want 10", got.Weight(1))
	}
	if got.Weight(2) != 55 {
		t.Fatalf("half-way default-weight instance weight=%d, want 55", got.Weight(2))
	}
	if got.Weight(3) != 200 {
		t.Fatalf("warm weight=2 instance weight=%d, want 200", got.Weight(3))
	}
}

func TestApplySlowStartZeroAllocPassthroughWhenWarmed(t *testing.T) {
	now := time.Now()
	snap := discovery.ViewInstances([]discovery.ServiceInstance{
		{ID: "a", Weight: 50, RegisteredAt: now.Add(-2 * time.Minute).Format(time.RFC3339)},
	})
	got := ApplySlowStart(snap, 30*time.Second, now)
	if got.Weight(0) != 50 {
		t.Fatalf("weight=%d, want 50", got.Weight(0))
	}
	if ApplySlowStart(snap, 0, now).Weight(0) != 50 {
		t.Fatal("disabled slow start should pass through unchanged")
	}
}
