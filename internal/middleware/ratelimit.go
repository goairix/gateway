package middleware

import (
	"hash/fnv"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/goairix/gateway/internal/config"
)

const (
	rateLimitShards        = 64
	defaultRateLimitMaxKey = 100000
	maxInitialWindowCap    = 64
)

type limiter interface {
	allow(now time.Time) bool
}

type slidingWindowCounter struct {
	mu       sync.Mutex
	requests []time.Time
	qps      int
}

func (c *slidingWindowCounter) allow(now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	windowStart := now.Add(-time.Second)
	valid := c.requests[:0]
	for _, t := range c.requests {
		if t.After(windowStart) {
			valid = append(valid, t)
		}
	}
	c.requests = valid

	if len(c.requests) >= c.qps {
		return false
	}
	c.requests = append(c.requests, now)
	return true
}

type tokenBucket struct {
	mu         sync.Mutex
	tokens     float64
	maxTokens  float64
	refillRate float64
	lastRefill time.Time
}

func (tb *tokenBucket) allow(now time.Time) bool {
	tb.mu.Lock()
	defer tb.mu.Unlock()

	elapsed := now.Sub(tb.lastRefill).Seconds()
	if elapsed > 0 {
		tb.tokens += elapsed * tb.refillRate
		if tb.tokens > tb.maxTokens {
			tb.tokens = tb.maxTokens
		}
		tb.lastRefill = now
	}

	if tb.tokens < 1 {
		return false
	}
	tb.tokens--
	return true
}

type limiterEntry struct {
	lim        limiter
	lastAccess time.Time
}

type rateLimitShard struct {
	mu          sync.Mutex
	entries     map[string]*limiterEntry
	nextCleanup time.Time
}

// rateLimiter 使用 64 分片锁与容量上限，避免高并发单锁争用和 IP 轮换 OOM 攻击。
type rateLimiter struct {
	shards      [rateLimitShards]rateLimitShard
	maxPerShard int
	qps         int
	algorithm   string
	keyBy       string
	keyName     string
	ipExtractor *ClientIPExtractor
}

func newRateLimiter(globalCfg config.RateLimitConfig, routeCfg config.RouteRateLimitConfig, ipExtractor *ClientIPExtractor) *rateLimiter {
	algorithm := globalCfg.Algorithm
	if algorithm == "" {
		algorithm = "sliding_window"
	}
	maxKeys := globalCfg.MaxKeys
	if maxKeys <= 0 {
		maxKeys = defaultRateLimitMaxKey
	}
	maxPerShard := (maxKeys + rateLimitShards - 1) / rateLimitShards
	if maxPerShard < 1 {
		maxPerShard = 1
	}

	now := time.Now()
	keyBy := strings.ToLower(strings.TrimSpace(routeCfg.KeyBy))
	if keyBy == "" {
		keyBy = "ip"
	}
	rl := &rateLimiter{
		maxPerShard: maxPerShard,
		qps:         routeCfg.QPS,
		algorithm:   algorithm,
		keyBy:       keyBy,
		keyName:     strings.TrimSpace(routeCfg.KeyName),
		ipExtractor: ipExtractor,
	}
	for i := range rl.shards {
		rl.shards[i].entries = make(map[string]*limiterEntry)
		rl.shards[i].nextCleanup = now.Add(5 * time.Minute)
	}
	return rl
}

func shardIndex(key string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return h.Sum32() & (rateLimitShards - 1)
}

func (rl *rateLimiter) getLimiter(key string, now time.Time) (limiter, bool) {
	shard := &rl.shards[shardIndex(key)]
	shard.mu.Lock()
	defer shard.mu.Unlock()

	if !now.Before(shard.nextCleanup) {
		for k, entry := range shard.entries {
			if now.Sub(entry.lastAccess) > 10*time.Minute {
				delete(shard.entries, k)
			}
		}
		shard.nextCleanup = now.Add(5 * time.Minute)
	}

	if entry, ok := shard.entries[key]; ok {
		entry.lastAccess = now
		return entry.lim, true
	}

	// 容量满时先尝试清理已过期条目；仍满则淘汰最旧条目或拒绝，确保内存有界。
	if len(shard.entries) >= rl.maxPerShard {
		var oldestKey string
		var oldestTime time.Time
		for k, entry := range shard.entries {
			if now.Sub(entry.lastAccess) > time.Minute {
				delete(shard.entries, k)
				continue
			}
			if oldestKey == "" || entry.lastAccess.Before(oldestTime) {
				oldestKey = k
				oldestTime = entry.lastAccess
			}
		}
		if len(shard.entries) >= rl.maxPerShard {
			if oldestKey != "" {
				delete(shard.entries, oldestKey)
			} else {
				return nil, false
			}
		}
	}

	var l limiter
	switch rl.algorithm {
	case "token_bucket":
		l = &tokenBucket{
			tokens:     float64(rl.qps),
			maxTokens:  float64(rl.qps),
			refillRate: float64(rl.qps),
			lastRefill: now,
		}
	default:
		initCap := min(rl.qps, maxInitialWindowCap)
		l = &slidingWindowCounter{
			requests: make([]time.Time, 0, initCap),
			qps:      rl.qps,
		}
	}
	shard.entries[key] = &limiterEntry{lim: l, lastAccess: now}
	return l, true
}

func (rl *rateLimiter) extractKey(r *http.Request) string {
	switch rl.keyBy {
	case "claim":
		// 仅信任 Auth 中间件验签后写入请求上下文的 Claim，严防客户端伪造请求头绕过限流。
		if rl.keyName != "" {
			if val, ok := VerifiedClaim(r.Context(), rl.keyName); ok {
				return "claim:" + val
			}
		}
		return "ip:" + rl.ipExtractor.Extract(r)
	case "header":
		if rl.keyName != "" {
			if val := strings.TrimSpace(r.Header.Get(rl.keyName)); val != "" {
				return "header:" + val
			}
		}
		return "ip:" + rl.ipExtractor.Extract(r)
	default:
		return rl.ipExtractor.Extract(r)
	}
}

func (rl *rateLimiter) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		now := time.Now()
		key := rl.extractKey(r)
		l, ok := rl.getLimiter(key, now)
		if !ok || !l.allow(now) {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "请求过于频繁，请稍后重试", http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// NewRateLimit 创建路由级限流中间件。
func NewRateLimit(globalCfg config.RateLimitConfig, routeCfg config.RouteRateLimitConfig, routeName string, extractor ...*ClientIPExtractor) Middleware {
	if !routeCfg.Enabled {
		return func(next http.Handler) http.Handler { return next }
	}
	if routeCfg.QPS <= 0 {
		return func(http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "限流配置无效", http.StatusInternalServerError)
			})
		}
	}
	if globalCfg.Storage == "redis" {
		slog.Error("Redis 限流存储尚未实现，回退到本地内存模式", "route", routeName)
		globalCfg.Storage = "local"
	}
	var ex *ClientIPExtractor
	if len(extractor) > 0 {
		ex = extractor[0]
	}
	rl := newRateLimiter(globalCfg, routeCfg, ex)
	return rl.middleware
}
