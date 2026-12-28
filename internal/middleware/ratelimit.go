package middleware

import (
	"container/list"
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
	rateLimitIdleTTL       = 10 * time.Minute
)

type limiter interface {
	allow(now time.Time) bool
}

// slidingWindowCounter 使用 O(1) 时间、O(1) 空间的双窗口加权滑动计数算法（固定约 40 字节/key），
// 避免存储 []time.Time 在高 QPS + 大量 IP 场景下的 GB 级内存放大与 O(QPS) 锁内扫描。
type slidingWindowCounter struct {
	mu          sync.Mutex
	qps         float64
	windowStart int64 // 当前 1 秒窗口起点（UnixNano，向下对齐到秒）
	currCount   int
	prevCount   int
}

func (c *slidingWindowCounter) allow(now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	nowNs := now.UnixNano()
	const secNs = int64(time.Second)
	currWin := (nowNs / secNs) * secNs

	if c.windowStart == 0 {
		c.windowStart = currWin
	} else if currWin > c.windowStart {
		if currWin-c.windowStart == secNs {
			c.prevCount = c.currCount
		} else {
			c.prevCount = 0
		}
		c.currCount = 0
		c.windowStart = currWin
	}

	elapsedRatio := float64(nowNs-c.windowStart) / float64(secNs)
	if elapsedRatio < 0 {
		elapsedRatio = 0
	} else if elapsedRatio > 1 {
		elapsedRatio = 1
	}
	estimated := float64(c.prevCount)*(1.0-elapsedRatio) + float64(c.currCount)
	if estimated+1.0 > c.qps+1e-9 {
		return false
	}
	c.currCount++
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
	key        string
	lim        limiter
	lastAccess time.Time
}

type rateLimitShard struct {
	mu      sync.Mutex
	entries map[string]*list.Element
	lru     *list.List // front = 最近访问，back = 最久未访问，实现 O(1) 淘汰
}

// rateLimiter 使用 64 分片锁与每分片 O(1) LRU 容量上限，避免高并发单锁争用、满载全表扫描和 IP 轮换 OOM 攻击。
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
		rl.shards[i].entries = make(map[string]*list.Element)
		rl.shards[i].lru = list.New()
	}
	return rl
}

// shardIndex 使用零分配内联 FNV-1a 哈希计算分片下标。
func shardIndex(key string) uint32 {
	var h uint32 = 2166136261
	for i := 0; i < len(key); i++ {
		h ^= uint32(key[i])
		h *= 16777619
	}
	return h & (rateLimitShards - 1)
}

func (rl *rateLimiter) getLimiter(key string, now time.Time) (limiter, bool) {
	shard := &rl.shards[shardIndex(key)]
	shard.mu.Lock()
	defer shard.mu.Unlock()

	if elem, ok := shard.entries[key]; ok {
		entry := elem.Value.(*limiterEntry)
		entry.lastAccess = now
		shard.lru.MoveToFront(elem)
		return entry.lim, true
	}

	// O(1) 惰性清理队尾过期条目，达到容量上限时 O(1) 淘汰最久未访问条目，绝不持锁全表扫描。
	for i := 0; i < 4; i++ {
		back := shard.lru.Back()
		if back == nil {
			break
		}
		oldest := back.Value.(*limiterEntry)
		if now.Sub(oldest.lastAccess) <= rateLimitIdleTTL {
			break
		}
		delete(shard.entries, oldest.key)
		shard.lru.Remove(back)
	}
	for len(shard.entries) >= rl.maxPerShard {
		back := shard.lru.Back()
		if back == nil {
			break
		}
		oldest := back.Value.(*limiterEntry)
		delete(shard.entries, oldest.key)
		shard.lru.Remove(back)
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
		l = &slidingWindowCounter{
			qps: float64(rl.qps),
		}
	}
	elem := shard.lru.PushFront(&limiterEntry{key: key, lim: l, lastAccess: now})
	shard.entries[key] = elem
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
