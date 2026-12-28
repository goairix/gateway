package consul

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goairix/gateway/internal/discovery"
)

func TestConsulDiscovery_SyncOutageAndPing(t *testing.T) {
	var failCatalog atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/status/leader":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`"127.0.0.1:8300"`))
		case r.URL.Path == "/v1/catalog/services":
			if failCatalog.Load() {
				http.Error(w, "consul unavailable", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("X-Consul-Index", "10")
			_ = json.NewEncoder(w).Encode(map[string][]string{
				"consul":   {},
				"user-svc": {"http"},
			})
		case r.URL.Path == "/v1/health/service/user-svc":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"Node": map[string]any{"Address": "10.0.0.1"},
					"Service": map[string]any{
						"ID":      "user-1",
						"Service": "user-svc",
						"Address": "10.0.0.10",
						"Port":    8081,
						"Weights": map[string]int{"Passing": 5, "Warning": 1},
						"Meta":    map[string]string{"version": "v1.2", "zone": "az1"},
					},
					"Checks": []map[string]any{
						{"Status": "passing"},
					},
				},
				{
					"Node": map[string]any{"Address": "10.0.0.2"},
					"Service": map[string]any{
						"ID":      "user-2",
						"Service": "user-svc",
						"Address": "10.0.0.11",
						"Port":    8082,
					},
					"Checks": []map[string]any{
						{"Status": "critical"},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	d, err := New(&Config{
		Address:         addr,
		Tag:             "http",
		RefreshInterval: 50 * time.Millisecond,
		WaitTime:        50 * time.Millisecond,
		Timeout:         2 * time.Second,
	})
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	defer d.Stop()

	instances, err := d.GetInstances("user-svc")
	if err != nil {
		t.Fatalf("GetInstances() error: %v", err)
	}
	if len(instances) != 1 || instances[0].ID != "user-1" || instances[0].Host != "10.0.0.10" ||
		instances[0].Port != 8081 || instances[0].Weight != 5 || instances[0].Version != "v1.2" {
		t.Fatalf("unexpected instances: %+v", instances)
	}

	inv := d.Inventory()
	if inv.Source != "consul" || !inv.Available || len(inv.Services) != 1 || len(inv.Services[0].Instances) != 2 {
		t.Fatalf("unexpected inventory: %+v", inv)
	}

	if err := d.Ping(context.Background()); err != nil {
		t.Fatalf("Ping() error: %v", err)
	}

	// Simulate outage: cache must remain routable while Available turns false.
	failCatalog.Store(true)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !d.Inventory().Available {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if d.Inventory().Available {
		t.Fatal("expected inventory Available=false during outage")
	}
	cached, err := d.GetInstances("user-svc")
	if err != nil || len(cached) != 1 || cached[0].ID != "user-1" {
		t.Fatalf("expected stale cache to remain routable during outage, got %+v err=%v", cached, err)
	}
}

func TestConsulDriverRegistered(t *testing.T) {
	if _, err := discovery.Open("consul", nil); err == nil {
		t.Fatal("expected error for nil consul config")
	}
}
