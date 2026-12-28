package middleware

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/goairix/gateway/internal/config"
)

func TestConcurrencyLimitBulkhead(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	h := NewConcurrencyLimit(config.RouteConcurrencyConfig{Enabled: true, MaxConcurrent: 2})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-release
		w.WriteHeader(http.StatusOK)
	}))

	var wg sync.WaitGroup
	var okCount, rejectCount atomic.Int32
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/slow", nil))
			if rec.Code == http.StatusOK {
				okCount.Add(1)
			}
		}()
	}

	<-started
	<-started

	// 3rd concurrent request must be immediately rejected with 503
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, httptest.NewRequest(http.MethodGet, "/slow", nil))
	if rec3.Code != http.StatusServiceUnavailable || rec3.Header().Get("Retry-After") != "1" {
		t.Fatalf("3rd request code=%d retry-after=%q, want 503 & 1", rec3.Code, rec3.Header().Get("Retry-After"))
	}
	rejectCount.Add(1)

	close(release)
	wg.Wait()

	if okCount.Load() != 2 || rejectCount.Load() != 1 {
		t.Fatalf("ok=%d reject=%d, want 2 & 1", okCount.Load(), rejectCount.Load())
	}

	// After slots are freed, subsequent request succeeds (and panic also releases slot)
	panicHandler := NewConcurrencyLimit(config.RouteConcurrencyConfig{Enabled: true, MaxConcurrent: 1})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/panic" {
			panic("boom")
		}
		w.WriteHeader(http.StatusOK)
	}))
	func() {
		defer func() { _ = recover() }()
		panicHandler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/panic", nil))
	}()
	recAfter := httptest.NewRecorder()
	panicHandler.ServeHTTP(recAfter, httptest.NewRequest(http.MethodGet, "/ok", nil))
	if recAfter.Code != http.StatusOK {
		t.Fatalf("slot leaked after panic, status=%d", recAfter.Code)
	}
}

func TestRateLimitMultiDimensionHeaderAndClaim(t *testing.T) {
	globalCfg := config.RateLimitConfig{Storage: "local", Algorithm: "sliding_window"}
	routeCfg := config.RouteRateLimitConfig{
		Enabled: true,
		QPS:     1,
		KeyBy:   "header",
		KeyName: "X-Tenant-ID",
	}
	h := NewRateLimit(globalCfg, routeCfg, "orders", NewClientIPExtractor(nil))(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	reqA1 := httptest.NewRequest(http.MethodGet, "/orders", nil)
	reqA1.RemoteAddr = "10.0.0.1:1234"
	reqA1.Header.Set("X-Tenant-ID", "tenant-a")
	recA1 := httptest.NewRecorder()
	h.ServeHTTP(recA1, reqA1)
	if recA1.Code != http.StatusOK {
		t.Fatalf("tenant-a #1 status=%d, want 200", recA1.Code)
	}

	// Same IP, different tenant gets its own quota
	reqB1 := httptest.NewRequest(http.MethodGet, "/orders", nil)
	reqB1.RemoteAddr = "10.0.0.1:1234"
	reqB1.Header.Set("X-Tenant-ID", "tenant-b")
	recB1 := httptest.NewRecorder()
	h.ServeHTTP(recB1, reqB1)
	if recB1.Code != http.StatusOK {
		t.Fatalf("tenant-b #1 status=%d, want 200", recB1.Code)
	}

	// Same tenant from different IP is rate-limited
	reqA2 := httptest.NewRequest(http.MethodGet, "/orders", nil)
	reqA2.RemoteAddr = "10.0.0.2:5678"
	reqA2.Header.Set("X-Tenant-ID", "tenant-a")
	recA2 := httptest.NewRecorder()
	h.ServeHTTP(recA2, reqA2)
	if recA2.Code != http.StatusTooManyRequests {
		t.Fatalf("tenant-a #2 status=%d, want 429", recA2.Code)
	}

	// Missing header falls back to IP isolation instead of collapsing into one bucket
	reqAnon1 := httptest.NewRequest(http.MethodGet, "/orders", nil)
	reqAnon1.RemoteAddr = "10.0.0.3:1111"
	recAnon1 := httptest.NewRecorder()
	h.ServeHTTP(recAnon1, reqAnon1)
	if recAnon1.Code != http.StatusOK {
		t.Fatalf("anon ip1 status=%d, want 200", recAnon1.Code)
	}
	reqAnon2 := httptest.NewRequest(http.MethodGet, "/orders", nil)
	reqAnon2.RemoteAddr = "10.0.0.4:2222"
	recAnon2 := httptest.NewRecorder()
	h.ServeHTTP(recAnon2, reqAnon2)
	if recAnon2.Code != http.StatusOK {
		t.Fatalf("anon ip2 status=%d, want 200", recAnon2.Code)
	}
}
