package middleware

import (
	"bytes"
	"container/list"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goairix/gateway/internal/config"
)

const (
	defaultCacheTTL           = 30 * time.Second
	defaultCacheMaxEntries    = 1000
	defaultCacheMaxBodySize   = 256 * 1024       // 256 KiB（与配置文档对齐）
	defaultCacheMaxTotalBytes = 64 * 1024 * 1024 // 单路由缓存总字节上限 64 MiB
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
	mu            sync.Mutex
	maxEntries    int
	maxBodySize   int64
	maxTotalBytes int64
	totalBytes    int64
	defaultTTL    time.Duration
	varyHeaders   []string
	varySet       map[string]struct{}
	bypassHeaders []string
	entries       map[string]*list.Element
	order         *list.List // front = most recently used
	flights       map[string]*cacheFlight
}

func newResponseLRUCache(cfg config.RouteCacheConfig, bypassHeaders []string) *responseLRUCache {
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
	varyHeaders := make([]string, 0, len(cfg.VaryHeaders))
	varySet := make(map[string]struct{}, len(cfg.VaryHeaders))
	for _, h := range cfg.VaryHeaders {
		canon := textproto.CanonicalMIMEHeaderKey(strings.TrimSpace(h))
		if canon != "" {
			if _, dup := varySet[canon]; !dup {
				varySet[canon] = struct{}{}
				varyHeaders = append(varyHeaders, canon)
			}
		}
	}
	bypass := make([]string, 0, len(bypassHeaders))
	for _, h := range bypassHeaders {
		if canon := textproto.CanonicalMIMEHeaderKey(strings.TrimSpace(h)); canon != "" {
			bypass = append(bypass, canon)
		}
	}
	return &responseLRUCache{
		maxEntries:    maxEntries,
		maxBodySize:   maxBody,
		maxTotalBytes: defaultCacheMaxTotalBytes,
		defaultTTL:    ttl,
		varyHeaders:   varyHeaders,
		varySet:       varySet,
		bypassHeaders: bypass,
		entries:       make(map[string]*list.Element, min(maxEntries, 64)),
		order:         list.New(),
		flights:       make(map[string]*cacheFlight),
	}
}

func (c *responseLRUCache) cacheKey(r *http.Request) string {
	var b strings.Builder
	b.WriteString(strings.ToLower(r.Host))
	b.WriteByte(0)
	b.WriteString(r.URL.RequestURI())
	for _, h := range c.varyHeaders {
		b.WriteByte(0)
		b.WriteString(h)
		b.WriteByte('=')
		b.WriteString(strings.Join(r.Header.Values(h), ","))
	}
	return b.String()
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
		c.removeElemLocked(elem)
		return nil, false
	}
	c.order.MoveToFront(elem)
	return item, true
}

func (c *responseLRUCache) put(item *cachedResponse) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[item.key]; ok {
		old := elem.Value.(*cachedResponse)
		c.totalBytes -= int64(len(old.body))
		elem.Value = item
		c.totalBytes += int64(len(item.body))
		c.order.MoveToFront(elem)
		c.evictLocked()
		return
	}
	elem := c.order.PushFront(item)
	c.entries[item.key] = elem
	c.totalBytes += int64(len(item.body))
	c.evictLocked()
}

func (c *responseLRUCache) evictLocked() {
	for c.order.Len() > c.maxEntries || (c.totalBytes > c.maxTotalBytes && c.order.Len() > 1) {
		back := c.order.Back()
		if back == nil {
			break
		}
		c.removeElemLocked(back)
	}
}

func (c *responseLRUCache) removeElemLocked(elem *list.Element) {
	item := elem.Value.(*cachedResponse)
	c.totalBytes -= int64(len(item.body))
	delete(c.entries, item.key)
	c.order.Remove(elem)
}

// NewResponseCache 创建路由级热点 GET 响应缓存中间件（有界 LRU + singleflight 防击穿）。
// 使用隔离的响应头快照防止外层 Gzip/CORS 污染缓存；自动绕过鉴权、Cookie、Upgrade、SSE 及不可缓存响应。
func NewResponseCache(cfg config.RouteCacheConfig, bypassHeaders ...string) Middleware {
	if !cfg.Enabled {
		return func(next http.Handler) http.Handler { return next }
	}
	cache := newResponseLRUCache(cfg, bypassHeaders)

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !cache.isCacheableRequest(r) {
				next.ServeHTTP(w, r)
				return
			}

			key := cache.cacheKey(r)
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
					next.ServeHTTP(w, r)
					return
				case <-r.Context().Done():
					return
				}
			}
			flight := &cacheFlight{done: make(chan struct{})}
			cache.flights[key] = flight
			cache.mu.Unlock()

			var flightOnce sync.Once
			releaseFlight := func(entry *cachedResponse) {
				flightOnce.Do(func() {
					cache.mu.Lock()
					if cache.flights[key] == flight {
						delete(cache.flights, key)
					}
					flight.entry = entry
					close(flight.done)
					cache.mu.Unlock()
				})
			}

			var stored *cachedResponse
			defer func() {
				releaseFlight(stored)
			}()

			// 回源时剥离 Accept-Encoding，确保缓存始终存储未压缩副本，由外层 Compression 按客户端能力压缩。
			upstreamReq := r
			if r.Header.Get("Accept-Encoding") != "" {
				cloned := r.Clone(r.Context())
				cloned.Header.Del("Accept-Encoding")
				upstreamReq = cloned
			}

			rec := newCacheRecorder(w, cache.maxBodySize, func(statusCode int, h http.Header) bool {
				return cache.isCacheableResponse(statusCode, h)
			}, func() {
				// 一旦确认不可缓存（如非 200、SSE 或响应体超过 maxBodySize），立即唤醒等待中的并发请求，避免阻塞流式响应。
				releaseFlight(nil)
			})

			next.ServeHTTP(rec, upstreamReq)
			rec.finish()

			if !rec.overflow && rec.cacheable && rec.upstreamHeaders != nil {
				ttl := effectiveCacheTTL(cache.defaultTTL, rec.upstreamHeaders.Get("Cache-Control"))
				if ttl > 0 {
					clonedHeaders := rec.upstreamHeaders.Clone()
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

func (c *responseLRUCache) isCacheableRequest(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	// 任何已通过 Auth 中间件验证身份的请求（含 query API Key 或自定义认证器）一律绕过共享缓存，杜绝跨用户数据泄露。
	if _, authed := VerifiedIdentity(r.Context()); authed {
		return false
	}
	if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("Upgrade") != "" {
		return false
	}
	if strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/event-stream") {
		return false
	}
	for _, h := range c.bypassHeaders {
		if r.Header.Get(h) != "" {
			return false
		}
	}
	if cc := strings.ToLower(r.Header.Get("Cache-Control")); strings.Contains(cc, "no-store") || strings.Contains(cc, "no-cache") {
		return false
	}
	return true
}

func (c *responseLRUCache) isCacheableResponse(statusCode int, h http.Header) bool {
	if statusCode != http.StatusOK {
		return false
	}
	if h.Get("Set-Cookie") != "" || h.Get("Content-Encoding") != "" {
		return false
	}
	if strings.HasPrefix(strings.ToLower(h.Get("Content-Type")), "text/event-stream") {
		return false
	}
	cc := strings.ToLower(h.Get("Cache-Control"))
	if strings.Contains(cc, "no-store") || strings.Contains(cc, "no-cache") || strings.Contains(cc, "private") {
		return false
	}
	for _, v := range h.Values("Vary") {
		for _, field := range strings.Split(v, ",") {
			name := textproto.CanonicalMIMEHeaderKey(strings.TrimSpace(field))
			if name == "" || name == "Accept-Encoding" {
				continue
			}
			if name == "*" {
				return false
			}
			if _, ok := c.varySet[name]; !ok {
				return false
			}
		}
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
	copyHeaderInto(dst, item.header)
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

// cacheRecorder 使用独立的 http.Header 接收上游响应头，在写出前快照保存，
// 避免外层 Gzip（Content-Encoding）或 CORS（Access-Control-Allow-Origin）修改污染缓存条目。
type cacheRecorder struct {
	w               http.ResponseWriter
	header          http.Header
	upstreamHeaders http.Header
	maxBody         int64
	statusCode      int
	wroteHeader     bool
	cacheable       bool
	overflow        bool
	checkCacheable  func(int, http.Header) bool
	onUncacheable   func()
	buf             bytes.Buffer
}

func newCacheRecorder(w http.ResponseWriter, maxBody int64, check func(int, http.Header) bool, onUncacheable func()) *cacheRecorder {
	return &cacheRecorder{
		w:              w,
		header:         make(http.Header),
		maxBody:        maxBody,
		statusCode:     http.StatusOK,
		checkCacheable: check,
		onUncacheable:  onUncacheable,
	}
}

func (r *cacheRecorder) Header() http.Header {
	return r.header
}

func (r *cacheRecorder) WriteHeader(code int) {
	if code >= 100 && code < 200 {
		copyHeaderInto(r.w.Header(), r.header)
		r.w.WriteHeader(code)
		return
	}
	if r.wroteHeader {
		return
	}
	r.statusCode = code
	r.wroteHeader = true
	r.cacheable = r.checkCacheable(code, r.header)
	if r.cacheable {
		r.upstreamHeaders = r.header.Clone()
	} else if r.onUncacheable != nil {
		r.onUncacheable()
	}
	dst := r.w.Header()
	copyHeaderInto(dst, r.header)
	dst.Set("X-Gateway-Cache", "MISS")
	r.w.WriteHeader(code)
}

func copyHeaderInto(dst, src http.Header) {
	for k, vals := range src {
		if strings.EqualFold(k, "Vary") {
			for _, v := range vals {
				for _, token := range strings.Split(v, ",") {
					if t := strings.TrimSpace(token); t != "" {
						addVaryHeader(dst, t)
					}
				}
			}
			continue
		}
		// 保留外层网关 CORS 中间件已写入的 Access-Control-* 头，防止上游头或缓存头覆盖网关 CORS 策略。
		if strings.HasPrefix(strings.ToLower(k), "access-control-") && len(dst.Values(k)) > 0 {
			continue
		}
		cp := make([]string, len(vals))
		copy(cp, vals)
		dst[k] = cp
	}
}

func (r *cacheRecorder) Write(p []byte) (int, error) {
	if !r.wroteHeader {
		r.WriteHeader(http.StatusOK)
	}
	if r.cacheable && !r.overflow {
		if int64(r.buf.Len()+len(p)) <= r.maxBody {
			r.buf.Write(p)
		} else {
			r.overflow = true
			r.buf.Reset()
			if r.onUncacheable != nil {
				r.onUncacheable()
			}
		}
	}
	return r.w.Write(p)
}

func (r *cacheRecorder) finish() {
	if !r.wroteHeader {
		r.WriteHeader(http.StatusOK)
	}
}

func (r *cacheRecorder) Flush() {
	if f, ok := r.w.(http.Flusher); ok {
		f.Flush()
	}
}

func (r *cacheRecorder) Unwrap() http.ResponseWriter {
	return r.w
}
