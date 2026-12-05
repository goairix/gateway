package discovery

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"testing"

	"github.com/goairix/gateway/pkg/logger"
	"github.com/goairix/registry"
)

func TestMain(m *testing.M) {
	// 日志按工作目录写入 var/logs，隔离测试产物。
	dir, err := os.MkdirTemp("", "gateway-discovery-test-")
	if err != nil {
		panic(err)
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			panic(err)
		}
	}()
	if err := os.Chdir(dir); err != nil {
		panic(err)
	}
	logger.InitLogger(false)
	m.Run()
}

func TestEtcdDiscovery_GetInstances_FromCache(t *testing.T) {
	d := &EtcdDiscovery{
		instances: map[string]serviceInstances{
			"user-svc": newServiceInstances([]ServiceInstance{
				{ID: "inst-1", Name: "user-svc", Host: "10.0.0.1", Port: 8081, Weight: 1, Status: StatusUp},
				{ID: "inst-2", Name: "user-svc", Host: "10.0.0.2", Port: 8082, Weight: 2, Status: StatusUp},
			}),
		},
	}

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
}

func TestEtcdDiscovery_GetInstances_NotFound(t *testing.T) {
	d := &EtcdDiscovery{
		instances: make(map[string]serviceInstances),
	}

	_, err := d.GetInstances("unknown-svc")
	if err == nil {
		t.Fatal("expected error for unknown service, got nil")
	}
}

func TestEtcdDiscovery_GetInstances_ReturnsCopy(t *testing.T) {
	d := &EtcdDiscovery{
		instances: map[string]serviceInstances{
			"svc": newServiceInstances([]ServiceInstance{
				{ID: "1", Name: "svc", Host: "10.0.0.1", Port: 8080, Status: StatusUp, Metadata: map[string]string{"k": "v"}},
			}),
		},
	}

	result, _ := d.GetInstances("svc")
	result[0].Host = "mutated"
	result[0].Metadata["k"] = "mutated"

	original, _ := d.GetInstances("svc")
	if original[0].Host == "mutated" {
		t.Fatal("GetInstances 未返回 slice 副本")
	}
	if original[0].Metadata["k"] == "mutated" {
		t.Fatal("GetInstances 未深拷贝 Metadata map")
	}
}

func TestEtcdDiscovery_GetInstances_FiltersNonUpStatus(t *testing.T) {
	d := &EtcdDiscovery{
		instances: map[string]serviceInstances{
			"user-svc": newServiceInstances([]ServiceInstance{
				{ID: "inst-1", Name: "user-svc", Host: "10.0.0.1", Port: 8081, Status: StatusUp},
				{ID: "inst-2", Name: "user-svc", Host: "10.0.0.2", Port: 8082, Status: StatusDown},
			}),
		},
	}

	instances, err := d.GetInstances("user-svc")
	if err != nil {
		t.Fatalf("GetInstances() error: %v", err)
	}
	if len(instances) != 1 {
		t.Fatalf("got %d instances, want 1 (only up status)", len(instances))
	}
	if instances[0].ID != "inst-1" {
		t.Errorf("expected inst-1, got %s", instances[0].ID)
	}
}

func TestEtcdDiscovery_GetInstances_AllDown(t *testing.T) {
	d := &EtcdDiscovery{
		instances: map[string]serviceInstances{
			"user-svc": newServiceInstances([]ServiceInstance{
				{ID: "inst-1", Name: "user-svc", Host: "10.0.0.1", Port: 8081, Status: StatusDown},
			}),
		},
	}

	_, err := d.GetInstances("user-svc")
	if err == nil {
		t.Fatal("expected error when all instances are down, got nil")
	}
}

func TestServiceInstanceIPv6Address(t *testing.T) {
	for _, host := range []string{"::1", "[::1]"} {
		if got := (ServiceInstance{Host: host, Port: 80}).Addr(); got != "[::1]:80" {
			t.Fatalf("host %q: %s", host, got)
		}
	}
}

func TestSnapshotOutageAndRecovery(t *testing.T) {
	d := &EtcdDiscovery{}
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

func BenchmarkEtcdDiscoveryLookup(b *testing.B) {
	for _, size := range []int{1, 16, 64} {
		instances := make([]ServiceInstance, size)
		for i := range instances {
			instances[i] = ServiceInstance{ID: strconv.Itoa(i), Status: StatusUp, Metadata: map[string]string{"zone": "east", "version": "v1"}}
		}
		d := &EtcdDiscovery{instances: map[string]serviceInstances{"svc": newServiceInstances(instances)}}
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
