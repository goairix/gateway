package loadbalancer

import (
	"sync"
	"testing"

	"github.com/goairix/gateway/internal/discovery"
)

func TestLeastConnAcquire(t *testing.T) {
	lc := NewLeastConn()
	snapshot := discovery.ViewInstances([]discovery.ServiceInstance{{ID: "a"}, {ID: "b"}})
	const clients = 40
	var wg sync.WaitGroup
	releases := make([]func(), clients)
	selected := make([]string, clients)
	for i := range clients {
		wg.Go(func() {
			inst, release, err := lc.Acquire("orders", snapshot)
			if err != nil {
				t.Error(err)
				return
			}
			selected[i], releases[i] = inst.ID, release
		})
	}
	wg.Wait()
	counts := map[string]int{}
	for _, id := range selected {
		counts[id]++
	}
	if counts["a"] != clients/2 || counts["b"] != clients/2 {
		t.Fatalf("held reservations %v", counts)
	}
	releases[0]()
	inst, release, err := lc.Acquire("orders", snapshot)
	if err != nil || inst.ID != selected[0] {
		t.Fatalf("released instance %q, selected %v, error %v", selected[0], inst, err)
	}
	release()
	for _, done := range releases[1:] {
		done()
	}
	_, release, err = lc.Acquire("orders", snapshot)
	if err != nil {
		t.Fatal(err)
	}
	other, releaseOther, err := lc.Acquire("billing", snapshot)
	if err != nil || other.ID != "a" {
		t.Fatalf("overlapping instance IDs in another service: %v, %v", other, err)
	}
	releaseOther()
	release()
	if len(lc.counters) != 0 {
		t.Fatalf("idle instances retained: %v", lc.counters)
	}
	if _, release, err := lc.Acquire("orders", discovery.InstanceSnapshot{}); err == nil || release != nil {
		t.Fatal("empty snapshot produced a reservation")
	}
}

func TestLeastConnSelectUsesManualCounts(t *testing.T) {
	lc := NewLeastConn()
	instances := []discovery.ServiceInstance{{ID: "a"}, {ID: "b"}}
	lc.IncrConn("a")
	inst, err := lc.Select(instances, nil)
	if err != nil || inst.ID != "b" {
		t.Fatalf("selected %v with an active connection on a: %v", inst, err)
	}
	lc.DecrConn("a")
	inst, err = lc.Select(instances, nil)
	if err != nil || inst.ID != "a" {
		t.Fatalf("selected %v after decrement: %v", inst, err)
	}
}
