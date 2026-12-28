package server

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goairix/gateway/internal/discovery"
	"github.com/goairix/gateway/internal/config"
	"github.com/golang-jwt/jwt/v5"
)

func upstreamInstance(t *testing.T, id, name string, srv *httptest.Server) discovery.ServiceInstance {
	t.Helper()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	return discovery.ServiceInstance{
		ID:     id,
		Name:   name,
		Host:   u.Hostname(),
		Port:   port,
		Weight: 100,
		Status: discovery.StatusUp,
	}
}

type mapDiscovery map[string][]discovery.ServiceInstance

func (m mapDiscovery) GetInstances(serviceName string) ([]discovery.ServiceInstance, error) {
	return m[serviceName], nil
}
func (m mapDiscovery) Watch(string, func([]discovery.ServiceInstance)) error { return nil }
func (m mapDiscovery) Stop() error                                           { return nil }

func TestServerPipelineAdvancedFeatures(t *testing.T) {
	var primaryHits atomic.Int32
	var mirrorHits atomic.Int32
	mirrorDone := make(chan struct{}, 2)

	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Upstream-Secret", "hide-me")
		_, _ = w.Write([]byte(`{"path":"` + r.URL.Path + `","user":"` + r.Header.Get("X-User-Id") + `","pad":"` + strings.Repeat("x", 1200) + `"}`))
	}))
	defer primary.Close()

	shadow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mirrorHits.Add(1)
		w.WriteHeader(http.StatusAccepted)
		select {
		case mirrorDone <- struct{}{}:
		default:
		}
	}))
	defer shadow.Close()

	disc := mapDiscovery{
		"catalog-svc": {upstreamInstance(t, "cat-1", "catalog-svc", primary)},
		"shadow-svc":  {upstreamInstance(t, "sh-1", "shadow-svc", shadow)},
	}

	cfg := &config.Config{
		Server: config.ServerConfig{Listen: ":0"},
		Health: config.HealthConfig{Path: "/health"},
		AuthSchemes: map[string]config.AuthSchemeConfig{
			"jwt-hs": {
				Type: "jwt",
				JWT: &config.JWTConfig{
					Header:          "Authorization",
					Secret:          "super-secret-test-key",
					Algorithms:      []string{"HS256"},
					ClaimsToHeaders: map[string]string{"sub": "X-User-Id"},
				},
			},
		},
		Routes: []config.RouteConfig{
			{
				Name:    "catalog-get",
				Prefix:  "/api/catalog",
				Hosts:   []string{"shop.example.com"},
				Methods: []string{"GET"},
				Service: "catalog-svc",
				Timeout: 5 * time.Second,
				Mirror:  &config.MirrorConfig{Service: "shadow-svc", Ratio: 1.0, Timeout: 2 * time.Second},
				Middleware: config.RouteMiddlewareConfig{
					Compression: &config.RouteCompressionConfig{Enabled: true, MinLength: 512},
					Cache:       &config.RouteCacheConfig{Enabled: true, TTL: 10 * time.Second, MaxEntries: 64},
					Rewrite: &config.RouteRewriteConfig{
						AddResponseHeaders:    map[string]string{"X-Gateway": "v1"},
						RemoveResponseHeaders: []string{"X-Upstream-Secret"},
					},
				},
			},
			{
				Name:    "protected-claim-rl",
				Prefix:  "/api/private",
				Service: "catalog-svc",
				Timeout: 5 * time.Second,
				Middleware: config.RouteMiddlewareConfig{
					Auth: &config.RouteAuthConfig{Scheme: "jwt-hs", Mode: "required"},
					RateLimit: &config.RouteRateLimitConfig{
						Enabled: true,
						QPS:     1,
						KeyBy:   "claim",
						KeyName: "X-User-Id",
					},
				},
			},
		},
	}

	srv := New(cfg, disc)
	h := srv.httpServer.Handler

	// 1. Host + Method match + Gzip compression + Response header rewrite + Cache MISS -> HIT + Mirror
	req1 := httptest.NewRequest(http.MethodGet, "http://shop.example.com/api/catalog/items", nil)
	req1.Header.Set("Accept-Encoding", "gzip")
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("req1 status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	if rec1.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected gzip, got %q", rec1.Header().Get("Content-Encoding"))
	}
	if rec1.Header().Get("X-Gateway") != "v1" || rec1.Header().Get("X-Upstream-Secret") != "" {
		t.Fatalf("response rewrite failed: %+v", rec1.Header())
	}
	if rec1.Header().Get("X-Gateway-Cache") != "MISS" {
		t.Fatalf("req1 cache=%q, want MISS", rec1.Header().Get("X-Gateway-Cache"))
	}
	gz, err := gzip.NewReader(rec1.Body)
	if err != nil {
		t.Fatal(err)
	}
	decoded, _ := io.ReadAll(gz)
	_ = gz.Close()
	if !strings.Contains(string(decoded), `"/api/catalog/items"`) {
		t.Fatalf("unexpected decoded body: %s", string(decoded))
	}

	// Wait for mirror delivery
	select {
	case <-mirrorDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for mirrored request")
	}
	if mirrorHits.Load() < 1 {
		t.Fatalf("expected mirror hit, got %d", mirrorHits.Load())
	}

	// Second request hits cache without calling primary again (and still compresses for gzip client)
	req2 := httptest.NewRequest(http.MethodGet, "http://shop.example.com/api/catalog/items", nil)
	req2.Header.Set("Accept-Encoding", "gzip")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || rec2.Header().Get("X-Gateway-Cache") != "HIT" || primaryHits.Load() != 1 {
		t.Fatalf("req2 code=%d cache=%q primaryHits=%d", rec2.Code, rec2.Header().Get("X-Gateway-Cache"), primaryHits.Load())
	}

	// Wrong host returns 404
	reqWrongHost := httptest.NewRequest(http.MethodGet, "http://other.example.com/api/catalog/items", nil)
	recWrongHost := httptest.NewRecorder()
	h.ServeHTTP(recWrongHost, reqWrongHost)
	if recWrongHost.Code != http.StatusNotFound {
		t.Fatalf("wrong host status=%d, want 404", recWrongHost.Code)
	}

	// 2. Claim-based rate limit runs AFTER JWT Auth (user-1 and user-2 from same IP have independent buckets)
	signUser := func(sub string) string {
		s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"sub": sub,
			"exp": time.Now().Add(time.Hour).Unix(),
		}).SignedString([]byte("super-secret-test-key"))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	callPrivate := func(tok string) int {
		r := httptest.NewRequest(http.MethodGet, "http://api.local/api/private/data", nil)
		r.RemoteAddr = "10.0.0.9:1234"
		r.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code
	}
	tokA := signUser("user-a")
	tokB := signUser("user-b")
	if c := callPrivate(tokA); c != http.StatusOK {
		t.Fatalf("user-a #1 status=%d, want 200", c)
	}
	if c := callPrivate(tokB); c != http.StatusOK {
		t.Fatalf("user-b #1 status=%d, want 200", c)
	}
	if c := callPrivate(tokA); c != http.StatusTooManyRequests {
		t.Fatalf("user-a #2 status=%d, want 429", c)
	}
}
