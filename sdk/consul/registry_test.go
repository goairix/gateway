package consul

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goairix/gateway/sdk"
)

func TestConsulSDK_RegisterSetStatusDeregisterAndDiscovery(t *testing.T) {
	var mu sync.Mutex
	registered := make(map[string]map[string]any)
	checkStatus := make(map[string]string)
	var failHealth atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/v1/agent/service/register":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			id, _ := body["ID"].(string)
			mu.Lock()
			registered[id] = body
			mu.Unlock()
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/v1/agent/service/deregister/"):
			id := strings.TrimPrefix(r.URL.Path, "/v1/agent/service/deregister/")
			mu.Lock()
			delete(registered, id)
			delete(checkStatus, "service:"+id)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/v1/agent/check/update/"):
			checkID := strings.TrimPrefix(r.URL.Path, "/v1/agent/check/update/")
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			checkStatus[checkID] = body["Status"]
			mu.Unlock()
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodGet && r.URL.Path == "/v1/health/service/user-svc":
			if failHealth.Load() {
				http.Error(w, "consul outage", http.StatusServiceUnavailable)
				return
			}
			mu.Lock()
			entries := make([]map[string]any, 0, len(registered))
			for id, svc := range registered {
				st := checkStatus["service:"+id]
				if st == "" {
					st = "passing"
				}
				entries = append(entries, map[string]any{
					"Node": map[string]any{"Address": svc["Address"]},
					"Service": map[string]any{
						"ID":      id,
						"Service": svc["Name"],
						"Address": svc["Address"],
						"Port":    svc["Port"],
						"Meta":    svc["Meta"],
						"Weights": svc["Weights"],
					},
					"Checks": []map[string]any{{"Status": st}},
				})
			}
			mu.Unlock()
			w.Header().Set("X-Consul-Index", "1")
			_ = json.NewEncoder(w).Encode(entries)

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	reg, err := NewRegistry(addr,
		WithTag("http"),
		WithTTL(3*time.Second),
		WithRefreshInterval(30*time.Millisecond),
		WithWaitTime(50*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("NewRegistry() error: %v", err)
	}

	// Register instance
	inst, err := reg.Register(context.Background(), sdk.ServiceInstance{
		Name:    "user-svc",
		ID:      "u-1",
		Host:    "10.0.0.10",
		Port:    8081,
		Weight:  3,
		Version: "v1.0",
	})
	if err != nil {
		t.Fatalf("Register() error: %v", err)
	}

	// Invalid status must be rejected
	if err := reg.SetStatus(context.Background(), inst, "bogus"); err == nil {
		t.Fatal("expected error for invalid status")
	}

	// Discover via GetInstances
	set, err := reg.GetInstances(context.Background(), "user-svc")
	if err != nil {
		t.Fatalf("GetInstances() error: %v", err)
	}
	all := set.All()
	if len(all) != 1 || all[0].ID != "u-1" || all[0].Weight != 3 || all[0].Version != "v1.0" {
		t.Fatalf("unexpected discovered instances: %+v", all)
	}

	// Outage preserves cached InstanceSet
	failHealth.Store(true)
	time.Sleep(80 * time.Millisecond)
	setCached, err := reg.GetInstances(context.Background(), "user-svc")
	if err != nil || len(setCached.All()) != 1 {
		t.Fatalf("expected cache preserved on outage, got %+v err=%v", setCached.All(), err)
	}
	failHealth.Store(false)

	// SetStatus to draining marks check critical and removes instance from discovered set
	if err := reg.SetStatus(context.Background(), inst, sdk.StatusDraining); err != nil {
		t.Fatalf("SetStatus(draining) error: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(set.All()) == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(set.All()) != 0 {
		t.Fatalf("expected 0 routable instances while draining, got %+v", set.All())
	}

	// Close deregisters instance cleanly
	if err := reg.Close(); err != nil {
		t.Fatalf("Close() error: %v", err)
	}
	mu.Lock()
	remaining := len(registered)
	mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected 0 registered instances after Close, got %d", remaining)
	}
}
