package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goairix/gateway/internal/discovery"
	"github.com/goairix/gateway/internal/config"
	"github.com/gorilla/websocket"
)

func TestHTTPProxy_RetryFailoverToHealthyInstance(t *testing.T) {
	var badCalls atomic.Int32
	badBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		badCalls.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer badBackend.Close()

	var goodCalls atomic.Int32
	goodBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		goodCalls.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("recovered"))
	}))
	defer goodBackend.Close()

	badHost, badPort := parseHostPort(t, badBackend.URL)
	goodHost, goodPort := parseHostPort(t, goodBackend.URL)
	instBad := &discovery.ServiceInstance{ID: "bad-1", Name: "orders", Host: badHost, Port: badPort}
	instGood := &discovery.ServiceInstance{ID: "good-1", Name: "orders", Host: goodHost, Port: goodPort}

	route := &config.RouteConfig{
		Type:    "http",
		Service: "orders",
		Retry:   config.RetryConfig{Count: 2, Conditions: []string{"5xx"}},
	}

	d := NewDispatcher()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/orders", nil)
	d.ForwardWithSelector(w, req, route, instBad, func(exclude map[string]struct{}) (*discovery.ServiceInstance, func(), error) {
		if _, skip := exclude[instGood.ID]; !skip {
			return instGood, nil, nil
		}
		return instBad, nil, nil
	})

	if w.Code != http.StatusOK || w.Body.String() != "recovered" {
		t.Fatalf("expected failover 200 'recovered', got %d %q", w.Code, w.Body.String())
	}
	if badCalls.Load() != 1 || goodCalls.Load() != 1 {
		t.Fatalf("unexpected call counts: bad=%d good=%d", badCalls.Load(), goodCalls.Load())
	}
}

func TestHTTPProxy_CircuitBreakerOpensAfterThreshold(t *testing.T) {
	var calls atomic.Int32
	badBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer badBackend.Close()

	host, port := parseHostPort(t, badBackend.URL)
	inst := &discovery.ServiceInstance{ID: "inst-1", Name: "pay", Host: host, Port: port}
	route := &config.RouteConfig{
		Type:    "http",
		Service: "pay",
		CircuitBreaker: &config.CircuitBreakerConfig{
			Enabled:   true,
			Threshold: 2,
			Timeout:   time.Minute,
		},
	}

	d := NewDispatcher()
	// First 2 failures trip the circuit breaker.
	for i := 0; i < 2; i++ {
		w := httptest.NewRecorder()
		d.Forward(w, httptest.NewRequest(http.MethodGet, "/pay", nil), route, inst)
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("attempt %d: got %d, want 500", i+1, w.Code)
		}
	}

	// 3rd call must be short-circuited with 503 without hitting backend.
	w := httptest.NewRecorder()
	d.Forward(w, httptest.NewRequest(http.MethodGet, "/pay", nil), route, inst)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("open circuit got %d, want 503", w.Code)
	}
	if calls.Load() != 2 {
		t.Fatalf("open circuit still called backend: calls=%d", calls.Load())
	}
}

func TestHTTPProxy_StripsSpoofedXForwardedHeaders(t *testing.T) {
	var gotXFF, gotXFProto string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotXFF = r.Header.Get("X-Forwarded-For")
		gotXFProto = r.Header.Get("X-Forwarded-Proto")
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	host, port := parseHostPort(t, backend.URL)
	inst := &discovery.ServiceInstance{ID: "i1", Host: host, Port: port}
	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.RemoteAddr = "198.51.100.7:4321"
	req.Header.Set("X-Forwarded-For", "127.0.0.1")
	req.Header.Set("X-Forwarded-Proto", "https")

	w := httptest.NewRecorder()
	NewHTTPProxy().Forward(w, req, inst, false, "")
	if w.Code != http.StatusOK {
		t.Fatalf("got %d", w.Code)
	}
	if gotXFF != "198.51.100.7" {
		t.Fatalf("spoofed XFF survived: got %q, want 198.51.100.7", gotXFF)
	}
	if gotXFProto != "http" {
		t.Fatalf("spoofed X-Forwarded-Proto survived: got %q, want http", gotXFProto)
	}
}

func TestWebSocketProxy_RejectsCrossOriginByDefault(t *testing.T) {
	backendUpgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := backendUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, _, _ = conn.ReadMessage()
	}))
	defer backend.Close()

	host, port := parseHostPort(t, backend.URL)
	inst := &discovery.ServiceInstance{ID: "ws-1", Host: host, Port: port}
	d := NewDispatcher()
	d.SetAllowedOrigins([]string{"https://trusted.example"})
	route := &config.RouteConfig{Type: "websocket"}

	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.Forward(w, r, route, inst)
	}))
	defer gw.Close()

	wsURL := "ws" + strings.TrimPrefix(gw.URL, "http") + "/ws"

	// Untrusted origin must be rejected with 403.
	hdr := http.Header{"Origin": []string{"https://evil.attacker"}}
	_, resp, err := websocket.DefaultDialer.Dial(wsURL, hdr)
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 CSWSH rejection, got err=%v resp=%v", err, resp)
	}
	if resp.Body != nil {
		_ = resp.Body.Close()
	}

	// Allowed origin must succeed.
	hdr2 := http.Header{"Origin": []string{"https://trusted.example"}}
	conn, resp2, err := websocket.DefaultDialer.Dial(wsURL, hdr2)
	if resp2 != nil && resp2.Body != nil {
		_ = resp2.Body.Close()
	}
	if err != nil {
		t.Fatalf("trusted origin failed: %v", err)
	}
	_ = conn.Close()
}
