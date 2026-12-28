package discovery

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestStaticInventory(t *testing.T) {
	d := NewStaticDiscovery(&StaticConfig{Services: map[string][]StaticInstance{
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
