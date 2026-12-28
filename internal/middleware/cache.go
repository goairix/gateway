package middleware

import (
	"bytes"
	"container/list"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goairix/gateway/internal/config"
)

const (
	defaultCacheTTL         = 30 * time.Second
	defaultCacheMaxEntries  = 1024
	defaultCacheMaxBodySize = 1 << 20 // 1 MiB
)

type cachedResponse struct {
	key        string
	statusCode int
	header     http.Header
	body       []byte
	storedAt   time.Time
	expiresAt  time.Time
}

type cacheFlight struct {
	done  chan struct{}
	entry *cachedResponse
}

type responseLRUCache struct {
	mu          sync.Mutex
	maxEntries  int
	maxBodySize int64
	defaultTTL  time.Duration
	entries     map[string]*list.Element
	order       *list.List // front = most recently used
	flights     map[string]*cacheFlight
}

func newResponseLRUCache(cfg config.RouteCacheConfig) *responseLRUCache {
	ttl := cfg.TTL
	if ttl <= 0 {
		ttl = defaultCacheTTL
	}
	maxEntries := cfg.MaxEntries
	if maxEntries <= 0 {
		maxEntries = defaultCacheMaxEntries
	}
	maxBody := cfg.MaxBodySize
	if maxBody <= 0 {
		maxBody = defaultCacheMaxBodySize
	}
	return &responseLRUCache{
		maxEntries:  maxEntries,
		maxBodySize: maxBody,
		defaultTTL:  ttl,
		entries:     make(map[string]*list.Element, min(maxEntries, 64)),
		order:       list.New(),
		flights:     make(map[string]*cacheFlight),
	}
}

func (c *responseLRUCache) get(key string, now time.Time) (*cachedResponse, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	item := elem.Value.(*cachedResponse)
	if now.After(item.expiresAt) {
		c.order.Remove(elem)
		delete(c.entries, key)
		return nil, false
	}
	c.order.MoveToFront(elem)
	return item, true
}

func (c *responseLRUCache) put(item *cachedResponse) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[item.key]; ok {
		elem.Value = item
		c.order.MoveToFront(elem)
		return
	}
	for c.order.Len() >= c.maxEntries {
		back := c.order.Back()
		if back == nil {
			break
		}
		evicted := back.Value.(*cachedResponse)
		delete(c.entries, evicted.key)
		c.order.Remove(back)
	}
	elem := c.order.PushFront(item)
	c.entries[item.key] = elem
}

// NewResponseCache 创建路由级热点 GET 响应缓存中间件（有界 LRU + singleflight 防击穿）。
// 自动绕过带 Authorization / Cookie / no-cache 的请求，以及带 Set-Cookie / private / no-store 的响应。
func NewResponseCache(cfg config.RouteCacheConfig) Middleware {
	if !cfg.Enabled {
		return func(next http.Handler) http.Handler { return next }
	}
	cache := newResponseLRUCache(cfg)

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !isCacheableRequest(r) {
				next.ServeHTTP(w, r)
				return
			}

			key := r.Host + "\x00" + r.URL.RequestURI()
			now := time.Now()
			if item, ok := cache.get(key, now); ok {
				writeCachedResponse(w, item, now)
				return
			}

			// singleflight：相同 key 并发未命中时只放行一个回源请求，避免缓存击穿。
			cache.mu.Lock()
			if flight, exists := cache.flights[key]; exists {
				cache.mu.Unlock()
				select {
				case <-flight.done:
					if flight.entry != nil {
						writeCachedResponse(w, flight.entry, time.Now())
						return
					}
					// 领航请求结果不可缓存（如非 200 或超限），当前请求独立回源。
					next.ServeHTTP(w, r)
					return
				case <-r.Context().Done():
					return
				}
			}
			flight := &cacheFlight{done: make(chan struct{})}
			cache.flights[key] = flight
			cache.mu.Unlock()

			rec := newCacheRecorder(w, cache.maxBodySize)
			var stored *cachedResponse
			defer func() {
				cache.mu.Lock()
				delete(cache.flights, key)
				flight.entry = stored
				close(flight.done)
				cache.mu.Unlock()
			}()

			next.ServeHTTP(rec, r)
			rec.finish()

			if !rec.overflow && isCacheableResponse(rec.statusCode, rec.Header()) {
				ttl := effectiveCacheTTL(cache.defaultTTL, rec.Header().Get("Cache-Control"))
				if ttl > 0 {
					clonedHeaders := rec.Header().Clone()
					clonedHeaders.Del("X-Gateway-Cache")
					clonedHeaders.Del("Age")
					nowStored := time.Now()
					bodyCopy := append([]byte(nil), rec.buf.Bytes()...)
					stored = &cachedResponse{
						key:        key,
						statusCode: rec.statusCode,
						header:     clonedHeaders,
						body:       bodyCopy,
						storedAt:   nowStored,
						expiresAt:  nowStored.Add(ttl),
					}
					cache.put(stored)
				}
			}
		})
	}
}

func isCacheableRequest(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
		return false
	}
	if cc := strings.ToLower(r.Header.Get("Cache-Control")); strings.Contains(cc, "no-store") || strings.Contains(cc, "no-cache") {
		return false
	}
	return true
}

func isCacheableResponse(statusCode int, h http.Header) bool {
	if statusCode != http.StatusOK {
		return false
	}
	if h.Get("Set-Cookie") != "" {
		return false
	}
	if strings.HasPrefix(strings.ToLower(h.Get("Content-Type")), "text/event-stream") {
		return false
	}
	cc := strings.ToLower(h.Get("Cache-Control"))
	if strings.Contains(cc, "no-store") || strings.Contains(cc, "private") {
		return false
	}
	return true
}

func effectiveCacheTTL(defaultTTL time.Duration, cacheControl string) time.Duration {
	if cacheControl == "" {
		return defaultTTL
	}
	for _, part := range strings.Split(strings.ToLower(cacheControl), ",") {
		part = strings.TrimSpace(part)
		if val, ok := strings.CutPrefix(part, "max-age="); ok {
			secs, err := strconv.Atoi(strings.TrimSpace(val))
			if err != nil || secs <= 0 {
				return 0
			}
			upstreamTTL := time.Duration(secs) * time.Second
			if upstreamTTL < defaultTTL {
				return upstreamTTL
			}
		}
	}
	return defaultTTL
}

func writeCachedResponse(w http.ResponseWriter, item *cachedResponse, now time.Time) {
	dst := w.Header()
	for k, vals := range item.header {
		cp := make([]string, len(vals))
		copy(cp, vals)
		dst[k] = cp
	}
	age := int(now.Sub(item.storedAt).Seconds())
	if age < 0 {
		age = 0
	}
	dst.Set("Age", strconv.Itoa(age))
	dst.Set("X-Gateway-Cache", "HIT")
	dst.Set("Content-Length", strconv.Itoa(len(item.body)))
	w.WriteHeader(item.statusCode)
	_, _ = w.Write(item.body)
}

type cacheRecorder struct {
	http.ResponseWriter
	maxBody     int64
	statusCode  int
	wroteHeader bool
	overflow    bool
	buf         bytes.Buffer
}

func newCacheRecorder(w http.ResponseWriter, maxBody int64) *cacheRecorder {
	return &cacheRecorder{
		ResponseWriter: w,
		maxBody:        maxBody,
		statusCode:     http.StatusOK,
	}
}

func (r *cacheRecorder) WriteHeader(code int) {
	if r.wroteHeader {
		return
	}
	r.statusCode = code
	r.wroteHeader = true
	r.Header().Set("X-Gateway-Cache", "MISS")
	r.ResponseWriter.WriteHeader(code)
}

func (r *cacheRecorder) Write(p []byte) (int, error) {
	if !r.wroteHeader {
		r.WriteHeader(http.StatusOK)
	}
	if !r.overflow {
		if int64(r.buf.Len()+len(p)) <= r.maxBody {
			r.buf.Write(p)
		} else {
			r.overflow = true
			r.buf.Reset()
		}
	}
	return r.ResponseWriter.Write(p)
}

func (r *cacheRecorder) finish() {
	if !r.wroteHeader {
		r.WriteHeader(http.StatusOK)
	}
}

func (r *cacheRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (r *cacheRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}
