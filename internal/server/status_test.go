package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/goairix/gateway/internal/config"
)

func TestRouteStatusIsPrivateAndOmitsHeaderValues(t *testing.T) {
	cfg := &config.Config{Health: config.HealthConfig{Path: "/health"}, Routes: []config.RouteConfig{{
		Name: "users", Prefix: "/api/users", Service: "users", Timeout: 5 * time.Second,
		Middleware: config.RouteMiddlewareConfig{Rewrite: &config.RouteRewriteConfig{AddHeaders: map[string]string{"X-Token": "private-header-value"}}},
	}}}
	srv := New(cfg, &mockDiscovery{})
	st := srv.StatusHandler("test-token")
	req := httptest.NewRequest(http.MethodGet, "/routes/status", nil)
	w := httptest.NewRecorder()
	st.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("missing credentials: %d", w.Code)
	}
	req.Header.Set("Authorization", "Bearer test-token")
	w = httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status on traffic port: %d", w.Code)
	}
	w = httptest.NewRecorder()
	st.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), config.RouteDigest(cfg.Routes)) || strings.Contains(w.Body.String(), "private-header-value") {
		t.Fatal("unexpected status payload")
	}
}
