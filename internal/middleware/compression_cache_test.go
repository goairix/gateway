package middleware

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goairix/gateway/internal/config"
)

func TestCompressionGzipThresholdAndBypass(t *testing.T) {
	largeBody := strings.Repeat("hello-gateway-compression-", 100) // ~2600 bytes
	h := NewCompression(config.RouteCompressionConfig{Enabled: true, MinLength: 1024})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/large":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(largeBody))
		case "/small":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/sse":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(largeBody))
		}
	}))

	// Large JSON with Accept-Encoding: gzip -> compressed
	req := httptest.NewRequest(http.MethodGet, "/large", nil)
	req.Header.Set("Accept-Encoding", "gzip, deflate")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected gzip Content-Encoding, got %q", rec.Header().Get("Content-Encoding"))
	}
	gzr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	decoded, err := io.ReadAll(gzr)
	_ = gzr.Close()
	if err != nil || string(decoded) != largeBody {
		t.Fatalf("decompressed mismatch: err=%v len=%d", err, len(decoded))
	}

	// Small response -> not compressed
	reqSmall := httptest.NewRequest(http.MethodGet, "/small", nil)
	reqSmall.Header.Set("Accept-Encoding", "gzip")
	recSmall := httptest.NewRecorder()
	h.ServeHTTP(recSmall, reqSmall)
	if recSmall.Header().Get("Content-Encoding") != "" || recSmall.Body.String() != `{"ok":true}` {
		t.Fatalf("small body should not be compressed: ce=%q body=%q", recSmall.Header().Get("Content-Encoding"), recSmall.Body.String())
	}

	// SSE response -> never compressed even when large
	reqSSE := httptest.NewRequest(http.MethodGet, "/sse", nil)
	reqSSE.Header.Set("Accept-Encoding", "gzip")
	recSSE := httptest.NewRecorder()
	h.ServeHTTP(recSSE, reqSSE)
	if recSSE.Header().Get("Content-Encoding") != "" || recSSE.Body.String() != largeBody {
		t.Fatalf("SSE should bypass compression: ce=%q", recSSE.Header().Get("Content-Encoding"))
	}
}

func TestResponseCacheLRUAndSingleflight(t *testing.T) {
	var upstreamHits atomic.Int32
	gate := make(chan struct{})
	h := NewResponseCache(config.RouteCacheConfig{
		Enabled:     true,
		TTL:         5 * time.Second,
		MaxEntries:  2,
		MaxBodySize: 1024,
	})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := upstreamHits.Add(1)
		if r.URL.Path == "/hot" {
			<-gate
		}
		if r.URL.Path == "/private" {
			w.Header().Set("Cache-Control", "private")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"hit":` + strings.Repeat("1", int(n)) + `}`))
	}))

	// 5 concurrent requests for /hot coalesce into 1 upstream call via singleflight
	var wg sync.WaitGroup
	codes := make([]int, 5)
	cacheHeaders := make([]string, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://api.local/hot?k=1", nil))
			codes[idx] = rec.Code
			cacheHeaders[idx] = rec.Header().Get("X-Gateway-Cache")
		}(i)
	}
	time.Sleep(25 * time.Millisecond)
	close(gate)
	wg.Wait()

	if upstreamHits.Load() != 1 {
		t.Fatalf("singleflight expected 1 upstream hit, got %d", upstreamHits.Load())
	}

	// Follow-up request hits cache
	recHit := httptest.NewRecorder()
	h.ServeHTTP(recHit, httptest.NewRequest(http.MethodGet, "http://api.local/hot?k=1", nil))
	if recHit.Header().Get("X-Gateway-Cache") != "HIT" || upstreamHits.Load() != 1 {
		t.Fatalf("expected HIT without upstream call: header=%q hits=%d", recHit.Header().Get("X-Gateway-Cache"), upstreamHits.Load())
	}

	// Authenticated request bypasses cache
	reqAuth := httptest.NewRequest(http.MethodGet, "http://api.local/hot?k=1", nil)
	reqAuth.Header.Set("Authorization", "Bearer secret")
	recAuth := httptest.NewRecorder()
	h.ServeHTTP(recAuth, reqAuth)
	if recAuth.Header().Get("X-Gateway-Cache") != "" || upstreamHits.Load() != 2 {
		t.Fatalf("authenticated request must bypass cache: header=%q hits=%d", recAuth.Header().Get("X-Gateway-Cache"), upstreamHits.Load())
	}

	// Cache-Control: private is not stored
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "http://api.local/private", nil))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "http://api.local/private", nil))
	if upstreamHits.Load() != 4 {
		t.Fatalf("private response should not be cached: hits=%d, want 4", upstreamHits.Load())
	}
}
