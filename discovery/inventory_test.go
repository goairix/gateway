package discovery

import (
	"bytes"
	"encoding/json"
	"sync"
	"testing"

	"github.com/goairix/gateway/config"
	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
)

func TestStaticInventory(t *testing.T) {
	d := NewStaticDiscovery(&config.StaticDiscoveryConfig{Services: map[string][]config.StaticInstanceConfig{
		"unused": {},
		"api":    {{Host: "localhost", Port: 80, Weight: 2, Metadata: map[string]string{"secret": "private"}}},
	}})
	want := InventoryInstance{ControlID: "localhost:80", ID: "api-0", Host: "localhost", Port: 80, Weight: 2, Status: StatusUp}
	inv := d.Inventory()
	if inv.Source != "static" || !inv.Available || len(inv.Services) != 2 || inv.Services[0].Name != "api" ||
		inv.Services[0].Instances[0] != want || inv.Services[1].Name != "unused" || inv.Services[1].Instances == nil {
		t.Fatal(inv)
	}
	raw, err := json.Marshal(inv)
	if err != nil || bytes.Contains(raw, []byte("private")) || bytes.Contains(raw, []byte("metadata")) {
		t.Fatal(string(raw), err)
	}
	inv.Services[0].Instances[0].Host = "modified"
	instances, err := d.GetInstances("api")
	if err != nil {
		t.Fatal(err)
	}
	instances[0].ID = "modified"
	if got := d.Inventory().Services[0].Instances[0]; got != want {
		t.Fatal(got)
	}
}

func TestEtcdInventoryKeepsAllStatusesAndUsesRegistryKey(t *testing.T) {
	d := &EtcdDiscovery{prefix: "/services/", instances: make(map[string]serviceInstances)}
	put := func(key, value string) {
		d.handleEvent(t.Context(), &clientv3.Event{Type: clientv3.EventTypePut, Kv: &mvccpb.KeyValue{Key: []byte(key), Value: []byte(value)}})
	}
	put("/services/users/z", `{"service_name":"other","id":"wrong","status":"down","version":"v2","weight":3,"host":"localhost","port":81}`)
	put("/services/users/a", `{}`)
	put("/services/other/c", `{}`)
	inv := d.Inventory()
	if inv.Source != "etcd" || inv.Available || len(inv.Services) != 2 || inv.Services[0].Name != "other" || inv.Services[1].Name != "users" {
		t.Fatal(inv)
	}
	instances := inv.Services[1].Instances
	wantDown := InventoryInstance{ControlID: "z", ID: "z", Status: StatusDown, Host: "localhost", Port: 81, Weight: 3, Version: "v2"}
	if len(instances) != 2 || instances[0].ID != "a" || instances[0].Status != StatusUp || instances[1] != wantDown {
		t.Fatal(instances)
	}
	var readers sync.WaitGroup
	readers.Go(func() {
		for range 50 {
			d.Inventory().Services[1].Instances[1].Host = "modified"
		}
	})
	for range 50 {
		put("/services/users/z", `{"status":"up"}`)
	}
	readers.Wait()
	d.mu.Lock()
	d.available = true
	d.mu.Unlock()
	if !d.Inventory().Available || instances[1] != wantDown || d.Inventory().Services[1].Instances[1].Status != StatusUp {
		t.Fatal(inv, d.Inventory())
	}
}
