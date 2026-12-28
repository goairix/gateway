package middleware

import (
	"net/http"
	"sync/atomic"

	"github.com/goairix/gateway/internal/config"
)

// NewConcurrencyLimit 创建路由级并发隔离（Bulkhead）中间件。
// 当路由在途并发请求数达到 MaxConcurrent 时，直接返回 503 并附带 Retry-After，防止慢路由拖垮全局连接池；
// 启用但 MaxConcurrent <= 0 时遵循 fail-closed 原则返回 500。
func NewConcurrencyLimit(cfg config.RouteConcurrencyConfig) Middleware {
	if !cfg.Enabled {
		return func(next http.Handler) http.Handler { return next }
	}
	if cfg.MaxConcurrent <= 0 {
		return func(http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "并发限制配置无效", http.StatusInternalServerError)
			})
		}
	}
	maxConc := int64(cfg.MaxConcurrent)
	var inFlight atomic.Int64

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if inFlight.Add(1) > maxConc {
				inFlight.Add(-1)
				w.Header().Set("Retry-After", "1")
				http.Error(w, "当前路由并发已达上限，请稍后重试", http.StatusServiceUnavailable)
				return
			}
			defer inFlight.Add(-1)
			next.ServeHTTP(w, r)
		})
	}
}
