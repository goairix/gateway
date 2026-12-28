package etcd

import (
	"errors"
	"fmt"
	"strconv"
	"sync"
	"testing"

	"github.com/goairix/gateway/internal/discovery"
	"github.com/goairix/registry"
)

func TestEtcdDiscovery_GetInstances_FromCache(t *testing.T) {
	d := &Discovery{cache: discovery.NewCache("etcd")}
	d.cache.Replace(map[string][]discovery.ServiceInstance{
		"user-svc": {
			{ID: "inst-1", Name: "user-svc", Host: "10.0.0.1", Port: 8081, Weight: 1, Status: discovery.StatusUp, Metadata: map[string]string{"k": "v"}},
			{ID: "inst-2", Name: "user-svc", Host: "10.0.0.2", Port: 8082, Weight: 2, Status: discovery.StatusUp},
		},
	}, true)

	instances, err := d.GetInstances("user-svc")
	if err != nil {
		t.Fatalf("GetInstances() error: %v", err)
	}
	if len(instances) != 2 {
		t.Fatalf("got %d instances, want 2", len(instances))
	}
	if instances[0].Port != 8081 {
		t.Errorf("instances[0].Port = %d, want 8081", instances[0].Port)
	}
	instances[0].ID = "mutated"
	instances[0].Metadata["k"] = "mutated"
	original, _ := d.GetInstances("user-svc")
	if original[0].ID == "mutated" || original[0].Metadata["k"] == "mutated" {
		t.Fatal("GetInstances did not deep-clone slice/metadata")
	}
}

func TestEtcdDiscovery_FiltersNonUpAndAllDown(t *testing.T) {
	d := &Discovery{cache: discovery.NewCache("etcd")}
	d.cache.Replace(map[string][]discovery.ServiceInstance{
		"user-svc": {
			{ID: "inst-1", Name: "user-svc", Host: "10.0.0.1", Port: 8081, Status: discovery.StatusUp},
			{ID: "inst-2", Name: "user-svc", Host: "10.0.0.2", Port: 8082, Status: discovery.StatusDraining},
			{ID: "inst-3", Name: "user-svc", Host: "10.0.0.3", Port: 8083, Status: discovery.StatusDown},
		},
		"down-svc": {
			{ID: "inst-1", Name: "down-svc", Host: "10.0.0.1", Port: 8081, Status: discovery.StatusDown},
		},
	}, true)

	instances, err := d.GetInstances("user-svc")
	if err != nil || len(instances) != 1 || instances[0].ID != "inst-1" {
		t.Fatalf("unexpected instances: %+v, err=%v", instances, err)
	}
	if _, err := d.GetInstances("down-svc"); err == nil {
		t.Fatal("expected error when all instances are down")
	}
	if _, err := d.GetInstances("unknown-svc"); err == nil {
		t.Fatal("expected error for unknown service")
	}
}

func TestEtcdInventoryKeepsAllStatusesAndUsesRegistryKey(t *testing.T) {
	d := &Discovery{cache: discovery.NewCache("etcd")}
	snapshot := registry.Snapshot{Instances: []registry.Instance{
		{Scope: registry.Scope{Name: "users"}, ID: "z", Status: "down", Address: "localhost:81", Version: "v2", Weight: 3},
		{Scope: registry.Scope{Name: "users"}, ID: "a", Address: "localhost:80"},
		{Scope: registry.Scope{Name: "other"}, ID: "c", Address: "localhost:82"},
	}}
	d.apply(snapshot)
	inv := d.Inventory()
	if inv.Source != "etcd" || !inv.Available || len(inv.Services) != 2 || inv.Services[0].Name != "other" || inv.Services[1].Name != "users" {
		t.Fatal(inv)
	}
	instances := inv.Services[1].Instances
	wantDown := discovery.InventoryInstance{ControlID: "z", ID: "z", Status: discovery.StatusDown, Host: "localhost", Port: 81, Weight: 3, Version: "v2"}
	if len(instances) != 2 || instances[0].ID != "a" || instances[0].Status != discovery.StatusUp || instances[1] != wantDown {
		t.Fatal(instances)
	}
	var readers sync.WaitGroup
	readers.Go(func() {
		for range 50 {
			d.Inventory().Services[1].Instances[1].Host = "modified"
		}
	})
	for range 50 {
		snapshot.Instances[0].Status = "up"
		d.apply(snapshot)
	}
	readers.Wait()
	if !d.Inventory().Available || instances[1] != wantDown || d.Inventory().Services[1].Instances[1].Status != discovery.StatusUp {
		t.Fatal(inv, d.Inventory())
	}
}

func TestSnapshotOutageAndRecovery(t *testing.T) {
	d := &Discovery{cache: discovery.NewCache("etcd")}
	v := registry.Instance{Scope: registry.Scope{Name: "orders"}, ID: "one", Address: "[::1]:80", Weight: 2, Metadata: map[string]string{"zone": "north"}}
	d.apply(registry.Snapshot{Instances: []registry.Instance{v}})
	old, err := d.GetSnapshot("orders")
	if err != nil || old.Instance(0).Addr() != "[::1]:80" {
		t.Fatal(old, err)
	}
	d.apply(registry.Snapshot{Err: errors.New("offline")})
	cached, err := d.GetSnapshot("orders")
	if err != nil || cached.Len() != 1 || d.Inventory().Available {
		t.Fatal("outage lost cache", cached, err)
	}
	v.Address = "[::1]:81"
	d.apply(registry.Snapshot{Instances: []registry.Instance{v}, Err: errors.New("offline after update")})
	cached, err = d.GetSnapshot("orders")
	if err != nil || cached.Instance(0).Port != 81 || d.Inventory().Available {
		t.Fatal("lost newly cached address during outage", cached, err)
	}
	d.apply(registry.Snapshot{Instances: []registry.Instance{}, Err: errors.New("offline after removal")})
	if d.Inventory().Available || len(d.Inventory().Services) != 0 {
		t.Fatal("outage restored removed address", d.Inventory())
	}
	d.apply(registry.Snapshot{})
	if !d.Inventory().Available || len(d.Inventory().Services) != 0 {
		t.Fatal(d.Inventory())
	}
	if _, err := d.GetSnapshot("orders"); err == nil {
		t.Fatal("last instance still routable")
	}
	if old.Len() != 1 || old.Instance(0).Metadata["zone"] != "north" {
		t.Fatal(old)
	}
}

func TestEtcdStopZeroValueSafe(t *testing.T) {
	var d Discovery
	if err := d.Stop(); err != nil {
		t.Fatalf("Stop() on zero value returned error: %v", err)
	}
	if err := d.Stop(); err != nil {
		t.Fatalf("second Stop() returned error: %v", err)
	}
}

func BenchmarkEtcdDiscoveryLookup(b *testing.B) {
	for _, size := range []int{1, 16, 64} {
		instances := make([]discovery.ServiceInstance, size)
		for i := range instances {
			instances[i] = discovery.ServiceInstance{ID: strconv.Itoa(i), Status: discovery.StatusUp, Metadata: map[string]string{"zone": "east", "version": "v1"}}
		}
		d := &Discovery{cache: discovery.NewCache("etcd")}
		d.cache.Replace(map[string][]discovery.ServiceInstance{"svc": instances}, true)
		b.Run(fmt.Sprintf("GetInstances/%d", size), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_, err := d.GetInstances("svc")
				if err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("GetSnapshot/%d", size), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				snapshot, err := d.GetSnapshot("svc")
				if err != nil {
					b.Fatal(err)
				}
				_ = snapshot.Instance(snapshot.Len() - 1)
			}
		})
	}
}
