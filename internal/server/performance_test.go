package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/goairix/gateway/internal/config"
	"github.com/goairix/gateway/internal/discovery"
	"github.com/gorilla/websocket"
)

func backendInstance(t *testing.T, id string, h http.HandlerFunc) discovery.ServiceInstance {
	t.Helper()
	b := httptest.NewServer(h)
	t.Cleanup(b.Close)
	host, port := parseHostPort(t, b.URL)
	return discovery.ServiceInstance{ID: id, Host: host, Port: port, Status: discovery.StatusUp}
}

func TestRouteLimiterSharesQuotaAcrossRequests(t *testing.T) {
	inst := backendInstance(t, "one", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	cfg := &config.Config{Health: config.HealthConfig{Path: "/health"}, Routes: []config.RouteConfig{
		{Name: "orders", Prefix: "/orders", Service: "orders", Middleware: config.RouteMiddlewareConfig{RateLimit: &config.RouteRateLimitConfig{Enabled: true, QPS: 1}}},
	}}
	s := New(cfg, &mockDiscovery{instances: map[string][]discovery.ServiceInstance{"orders": {inst}}})
	for _, want := range []int{204, 429} {
		w := httptest.NewRecorder()
		s.httpServer.Handler.ServeHTTP(w, httptest.NewRequest("GET", "/orders", nil))
		if w.Code != want {
			t.Fatalf("status %d, want %d", w.Code, want)
		}
	}
}

func TestLeastConnTracksInFlightAcrossReload(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	first := backendInstance(t, "a", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hold" {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}
		_, _ = io.WriteString(w, "a")
	})
	second := backendInstance(t, "b", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "b") })
	cfg := &config.Config{Health: config.HealthConfig{Path: "/health"}, Routes: []config.RouteConfig{{Name: "svc", Prefix: "/", Service: "svc", LoadBalancer: "least_conn"}}}
	s := New(cfg, &mockDiscovery{instances: map[string][]discovery.ServiceInstance{"svc": {first, second}}})
	get := func(path string) string {
		w := httptest.NewRecorder()
		s.httpServer.Handler.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		return w.Body.String()
	}
	done := make(chan string, 1)
	go func() { done <- get("/hold") }()
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("first backend did not receive request")
	}
	s.Reload(cfg)
	if got := get("/next"); got != "b" {
		t.Errorf("busy backend selected: %q", got)
	}
	close(release)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("first request did not finish")
	}
	if got := get("/next"); got != "a" {
		t.Errorf("released backend not reused: %q", got)
	}
}

func TestReloadWebSocketLimitCountsOpenTunnels(t *testing.T) {
	upgrader := websocket.Upgrader{}
	inst := backendInstance(t, "one", func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, _, _ = conn.ReadMessage()
	})
	cfg := &config.Config{Health: config.HealthConfig{Path: "/health"}, Routes: []config.RouteConfig{{Name: "ws", Prefix: "/ws", Service: "ws", Type: "websocket"}}}
	s := New(cfg, &mockDiscovery{instances: map[string][]discovery.ServiceInstance{"ws": {inst}}})
	ts := httptest.NewServer(s.httpServer.Handler)
	defer ts.Close()
	url := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	conn, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	newCfg := *cfg
	newCfg.Routes = slices.Clone(cfg.Routes)
	newCfg.Routes[0].WebSocket = &config.WebSocketConfig{MaxConnections: 1}
	s.Reload(&newCfg)
	extra, resp, err := websocket.DefaultDialer.Dial(url, nil)
	if err == nil {
		extra.Close()
		t.Fatal("reload reset the active WebSocket count")
	}
	if resp == nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status %d", resp.StatusCode)
	}
}
