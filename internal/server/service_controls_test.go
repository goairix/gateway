package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/goairix/gateway/internal/config"
	"github.com/goairix/gateway/internal/discovery"
)

func TestServiceControlsReachCanaryAndBalancers(t *testing.T) {
	instance := func(id string) discovery.ServiceInstance {
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, id) }))
		t.Cleanup(backend.Close)
		host, port := parseHostPort(t, backend.URL)
		return discovery.ServiceInstance{ID: id, Host: host, Port: port, Weight: 1, Status: discovery.StatusUp}
	}
	a, b := instance("a"), instance("b")
	disc := &mockDiscovery{instances: map[string][]discovery.ServiceInstance{"api": {a, b}, "beta": {a}}}
	for _, strategy := range []string{"round_robin", "least_conn", "weighted"} {
		t.Run(strategy, func(t *testing.T) {
			cfg := &config.Config{Health: config.HealthConfig{Path: "/health"}, Routes: []config.RouteConfig{
				{Name: "api", Prefix: "/api", Service: "api", LoadBalancer: strategy,
					Canary: []config.CanaryRuleConfig{{Service: "beta", Match: &config.CanaryMatch{Headers: map[string]string{"X-Beta": "yes"}}}}},
			}, ServiceControls: []config.ServiceControl{{Service: "api", Instances: []config.InstanceControl{{ID: "a", Offline: true}}}, {Service: "beta", Paused: true}}}
			s := New(cfg, disc)
			probe := func(beta bool, status int) string {
				r := httptest.NewRequest("GET", "/api", nil)
				if beta {
					r.Header.Set("X-Beta", "yes")
				}
				w := httptest.NewRecorder()
				s.httpServer.Handler.ServeHTTP(w, r)
				if w.Code != status {
					t.Fatalf("status %d want %d", w.Code, status)
				}
				return w.Body.String()
			}
			if backend := probe(false, 200); backend != "b" {
				t.Fatal(backend)
			}
			probe(true, 503)
			updated := *cfg
			weight := 3
			updated.ServiceControls = []config.ServiceControl{{Service: "api", Instances: []config.InstanceControl{{ID: "a", Weight: &weight}}}}
			s.Reload(&updated)
			if backend := probe(true, 200); backend != "a" {
				t.Fatal(backend)
			}
			if strategy == "weighted" {
				count := 0
				for range 4 {
					if probe(false, 200) == "a" {
						count++
					}
				}
				if count != 3 {
					t.Fatalf("weighted share = %d/4", count)
				}
			}
		})
	}
}
