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

func TestCompressionAndCacheDoNotCorruptCachedResponse(t *testing.T) {
	payload := `{"data":"` + strings.Repeat("compressible-payload-", 80) + `"}`
	var hits atomic.Int32

	chain := Chain(
		NewCORS(config.CORSConfig{AllowedOrigins: []string{"https://app-a.test"}}),
		NewCompression(config.RouteCompressionConfig{Enabled: true, MinLength: 256}),
		NewResponseCache(config.RouteCacheConfig{
			Enabled:     true,
			TTL:         10 * time.Second,
			VaryHeaders: []string{"Accept-Language"},
		}),
	)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"v1"`)
		_, _ = w.Write([]byte(payload))
	}))

	// 1. MISS with Accept-Encoding: gzip + Origin: app-a.test
	req1 := httptest.NewRequest(http.MethodGet, "http://api.local/items", nil)
	req1.Header.Set("Accept-Encoding", "gzip")
	req1.Header.Set("Origin", "https://app-a.test")
	req1.Header.Set("Accept-Language", "zh-CN")
	rec1 := httptest.NewRecorder()
	chain.ServeHTTP(rec1, req1)
	if rec1.Header().Get("Content-Encoding") != "gzip" || rec1.Header().Get("X-Gateway-Cache") != "MISS" {
		t.Fatalf("req1 ce=%q cache=%q", rec1.Header().Get("Content-Encoding"), rec1.Header().Get("X-Gateway-Cache"))
	}
	if rec1.Header().Get("ETag") != `W/"v1"` {
		t.Fatalf("strong ETag not weakened under gzip: %q", rec1.Header().Get("ETag"))
	}
	gz1, err := gzip.NewReader(rec1.Body)
	if err != nil {
		t.Fatalf("req1 gzip decode failed: %v", err)
	}
	b1, _ := io.ReadAll(gz1)
	_ = gz1.Close()
	if string(b1) != payload {
		t.Fatalf("req1 decoded mismatch")
	}

	// 2. HIT with Accept-Encoding: gzip from disallowed Origin -> must STILL decompress cleanly and NOT leak app-a.test CORS header!
	req2 := httptest.NewRequest(http.MethodGet, "http://api.local/items", nil)
	req2.Header.Set("Accept-Encoding", "gzip")
	req2.Header.Set("Origin", "https://evil.test")
	req2.Header.Set("Accept-Language", "zh-CN")
	rec2 := httptest.NewRecorder()
	chain.ServeHTTP(rec2, req2)
	if rec2.Header().Get("X-Gateway-Cache") != "HIT" || rec2.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("req2 cache=%q ce=%q", rec2.Header().Get("X-Gateway-Cache"), rec2.Header().Get("Content-Encoding"))
	}
	if rec2.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("CORS header leaked from cache to disallowed origin: %q", rec2.Header().Get("Access-Control-Allow-Origin"))
	}
	gz2, err := gzip.NewReader(rec2.Body)
	if err != nil {
		t.Fatalf("req2 cached response corrupted gzip stream: %v", err)
	}
	b2, _ := io.ReadAll(gz2)
	_ = gz2.Close()
	if string(b2) != payload {
		t.Fatalf("req2 decoded mismatch: %q", string(b2))
	}

	// 3. HIT WITHOUT Accept-Encoding: gzip -> must receive uncompressed plaintext without Content-Encoding: gzip!
	req3 := httptest.NewRequest(http.MethodGet, "http://api.local/items", nil)
	req3.Header.Set("Accept-Encoding", "gzip;q=0.0")
	req3.Header.Set("Accept-Language", "zh-CN")
	rec3 := httptest.NewRecorder()
	chain.ServeHTTP(rec3, req3)
	if rec3.Header().Get("X-Gateway-Cache") != "HIT" || rec3.Header().Get("Content-Encoding") != "" {
		t.Fatalf("req3 cache=%q ce=%q", rec3.Header().Get("X-Gateway-Cache"), rec3.Header().Get("Content-Encoding"))
	}
	if rec3.Body.String() != payload {
		t.Fatalf("req3 body mismatch")
	}

	// 4. Different Vary header -> cache MISS
	req4 := httptest.NewRequest(http.MethodGet, "http://api.local/items", nil)
	req4.Header.Set("Accept-Language", "en-US")
	rec4 := httptest.NewRecorder()
	chain.ServeHTTP(rec4, req4)
	if rec4.Header().Get("X-Gateway-Cache") != "MISS" || hits.Load() != 2 {
		t.Fatalf("req4 expected MISS on different Vary header: cache=%q hits=%d", rec4.Header().Get("X-Gateway-Cache"), hits.Load())
	}
}
