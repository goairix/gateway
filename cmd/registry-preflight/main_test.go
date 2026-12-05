package main

import "testing"

func TestClusterPrefixIsolation(t *testing.T) {
	http := binding{Process: "gateway-legacy", Cluster: "primary", Protocol: "http", Prefix: "/services"}
	for _, tc := range []struct {
		prefix, cluster string
		conflict        bool
	}{
		{"/services/", "primary", true}, {"services/grpc", "primary", true}, {"/services-v2/", "primary", false},
		{"/services", "other", false}, {"", "primary", false},
	} {
		grpc := binding{Process: "grpc-publisher", Cluster: tc.cluster, Protocol: "grpc", Prefix: tc.prefix}
		if err := validate([]binding{grpc, http}); (err != nil) != tc.conflict {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}

func TestClusterIdentityCannotBePadded(t *testing.T) {
	bindings := []binding{
		{Process: "gateway", Cluster: "primary", Protocol: "http", Prefix: "/services"},
		{Process: "grpc", Cluster: " primary ", Protocol: "grpc", Prefix: "/services"},
	}
	if err := validate(bindings); err == nil {
		t.Fatal("whitespace bypassed cluster prefix validation")
	}
}
