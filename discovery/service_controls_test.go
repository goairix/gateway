package discovery

import (
	"testing"

	"github.com/goairix/gateway/internal/config"
)

func TestServiceControlsKeepSourceImmutable(t *testing.T) {
	d := &EtcdDiscovery{instances: map[string]serviceInstances{"api": newServiceInstances([]ServiceInstance{
		{ID: "down", Status: StatusDown}, {ID: "offline", Status: StatusUp}, {ID: "zero", Status: StatusUp, Weight: 3},
		{ID: "current", Status: StatusUp, Weight: 8, Metadata: map[string]string{"region": "test"}},
		{ID: "unmanaged", Status: StatusUp, Weight: 6},
	})}}
	weight, zero := 4, 0
	lookup := WithServiceControls(d.GetSnapshot, []config.ServiceControl{
		{Service: "api", Instances: []config.InstanceControl{
			{ID: "down", Weight: &weight}, {ID: "offline", Offline: true}, {ID: "zero", Weight: &zero},
			{ID: "current", Weight: &weight},
		}},
	})
	got, err := lookup("api")
	if err != nil || got.Len() != 2 || got.ID(0) != "current" || got.Weight(0) != 4 || got.ID(1) != "unmanaged" || got.Weight(1) != 6 || got.Instance(0).Metadata["region"] != "test" {
		t.Fatal(got, err)
	}
	if allocs := testing.AllocsPerRun(100, func() { _, _ = lookup("api") }); allocs != 0 {
		t.Fatalf("stable controlled snapshot allocates %v times", allocs)
	}
	source, err := d.GetSnapshot("api")
	if err != nil || source.Len() != 4 || source.Weight(2) != 8 {
		t.Fatal(source, err)
	}
	d.mu.Lock()
	d.instances["api"] = newServiceInstances([]ServiceInstance{{ID: "replacement", Status: StatusUp, Weight: 7}})
	d.mu.Unlock()
	refreshed, err := lookup("api")
	if err != nil || refreshed.Len() != 1 || refreshed.ID(0) != "replacement" || got.ID(0) != "current" {
		t.Fatal(refreshed, err)
	}
	for _, controls := range [][]config.ServiceControl{nil, {{Service: "other", Paused: true}}, {{Service: "api", Instances: []config.InstanceControl{{ID: "absent", Offline: true}}}}} {
		find := WithServiceControls(d.GetSnapshot, controls)
		if allocs := testing.AllocsPerRun(100, func() { _, _ = find("api") }); allocs != 0 {
			t.Fatalf("unchanged lookup allocates %v times", allocs)
		}
	}
}

func TestStaticControlsFollowEndpointAfterReordering(t *testing.T) {
	first := config.StaticInstanceConfig{Host: "::1", Port: 8080}
	second := config.StaticInstanceConfig{Host: "localhost", Port: 8081, ID: "secondary"}
	controls := []config.ServiceControl{{Service: "users", Instances: []config.InstanceControl{{ID: "[::1]:8080", Offline: true}, {ID: "secondary", Weight: new(3)}}}}
	for _, ordering := range [][]config.StaticInstanceConfig{{first, second}, {second, first}} {
		d := NewStaticDiscovery(&config.StaticDiscoveryConfig{Services: map[string][]config.StaticInstanceConfig{"users": ordering}})
		raw, _ := d.GetSnapshot("users")
		if raw.ID(0) != "users-0" {
			t.Fatal(raw)
		}
		active, err := WithServiceControls(d.GetSnapshot, controls)("users")
		if err != nil || active.Len() != 1 || active.Instance(0).Host != "localhost" || active.Weight(0) != 3 {
			t.Fatal(active, err)
		}
	}
}
