package server

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/goairix/gateway/internal/config"
	"github.com/goairix/gateway/internal/discovery"
)

func TestServer_Reload(t *testing.T) {
	disc := &mockDiscovery{
		instances: map[string][]discovery.ServiceInstance{
			"test-svc": {{Host: "127.0.0.1", Port: 9999, Weight: 1}},
		},
	}

	cfg := &config.Config{
		Server: config.ServerConfig{Listen: ":0"},
		CORS:   config.CORSConfig{AllowedOrigins: []string{"*"}},
		Health: config.HealthConfig{Path: "/health"},
		Routes: []config.RouteConfig{
			{
				Name:         "test",
				Prefix:       "/api/test",
				Service:      "test-svc",
				Timeout:      5 * time.Second,
				LoadBalancer: "round_robin",
			},
		},
	}

	srv := New(cfg, disc)

	// 初始请求 — /api/test 应匹配（后端不可达返回 502，但不是 404）
	req := httptest.NewRequest(http.MethodGet, "/api/test/hello", nil)
	w := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(w, req)
	if w.Code == http.StatusNotFound {
		t.Error("初始配置下 /api/test 不应返回 404")
	}

	// Reload：改变路由前缀
	newCfg := *cfg
	newCfg.Routes = []config.RouteConfig{
		{
			Name:         "test-v2",
			Prefix:       "/api/v2/test",
			Service:      "test-svc",
			Timeout:      5 * time.Second,
			LoadBalancer: "round_robin",
		},
	}
	srv.Reload(&newCfg)

	// 旧路由应返回 404
	req = httptest.NewRequest(http.MethodGet, "/api/test/hello", nil)
	w = httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Errorf("Reload 后旧路由应返回 404，实际: %d", w.Code)
	}

	// 新路由应匹配
	req = httptest.NewRequest(http.MethodGet, "/api/v2/test/hello", nil)
	w = httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(w, req)
	if w.Code == http.StatusNotFound {
		t.Error("Reload 后新路由不应返回 404")
	}
}

func TestReloadAppliedDistinguishesRequestAndStartupSettings(t *testing.T) {
	startup := &config.Config{Health: config.HealthConfig{Path: "/health"}}
	srv := New(startup, &mockDiscovery{})
	next := *startup
	next.Server.RoutePrefix = "/v2"
	next.Metrics.AdminTrafficEnabled = true
	next.Server.Listen = ":9009"
	next.Discovery.Static = &config.StaticDiscoveryConfig{}
	keys, err := srv.ReloadApplied(&next)
	if err != nil || !slices.Equal(keys, []string{"server.listen", "discovery"}) {
		t.Fatalf("pending fields %v, error %v", keys, err)
	}
	active := srv.handler.Load().status
	if *active.RoutePrefix != "/v2" || !*active.TrafficEnabled {
		t.Fatalf("request settings were not activated: %+v", active)
	}
	next.Server.Listen = startup.Server.Listen
	keys, err = srv.ReloadApplied(&next)
	if err != nil || !slices.Equal(keys, []string{"discovery"}) {
		t.Fatalf("outstanding fields %v, error %v", keys, err)
	}
	next.Discovery = startup.Discovery
	keys, err = srv.ReloadApplied(&next)
	if err != nil || len(keys) != 0 {
		t.Fatalf("reverted startup settings still pending: %v, %v", keys, err)
	}
}
