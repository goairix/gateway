package config

import "testing"

func TestDecodeServiceControls(t *testing.T) {
	for _, controls := range []string{
		"[{service: x}, {service: x}]",
		"[{service: x, instances: [{id: a}, {id: a}]}]",
		"[{service: x, instances: [{id: a, weight: -1}]}]",
		"[{service: x, instances: [{id: ''}]}]",
	} {
		if _, err := DecodeDocument([]byte("service_controls: " + controls)); err == nil {
			t.Fatal("accepted", controls)
		}
	}
	cfg, err := DecodeDocument([]byte("service_controls: [{service: x, instances: [{id: a, weight: 0}, {id: b, offline: true}]}]"))
	if err != nil {
		t.Fatal(err)
	}
	instances := cfg.ServiceControls[0].Instances
	if instances[0].Weight == nil || *instances[0].Weight != 0 || instances[1].Weight != nil || !instances[1].Offline {
		t.Fatal(instances)
	}
}

func TestStaticControlIDsAllowRepeatedAddressButRejectAmbiguousExplicitID(t *testing.T) {
	base := StaticInstanceConfig{Host: "backend", Port: 8080}
	other := StaticInstanceConfig{Host: "other", Port: 8081, ID: "backend:8080"}
	cfg := StaticDiscoveryConfig{Services: map[string][]StaticInstanceConfig{"api": {base, base}}}
	if err := validateStaticControlIDs(&cfg); err != nil {
		t.Fatal(err)
	}
	for _, instances := range [][]StaticInstanceConfig{{base, other}, {other, base}, {other, other}} {
		cfg.Services["api"] = instances
		if err := validateStaticControlIDs(&cfg); err == nil {
			t.Fatalf("accepted ambiguous selectors: %+v", instances)
		}
	}
}
