package middleware

import (
	"net/http"
	"time"

	"github.com/goairix/gateway/internal/metrics"
)

// NewMetrics 记录完成的请求及正在处理的请求/隧道数。
// resolve 在路径被改写前返回配置中的路由前缀和协议，避免原始 URL 造成高基数。
func NewMetrics(resolve func(*http.Request) (string, string)) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			route, kind := resolve(r)
			start := time.Now()
			sw := &statusWriter{ResponseWriter: w, statusCode: http.StatusOK}
			metrics.IncrActiveConn(kind)
			defer func() {
				metrics.DecrActiveConn(kind)
				metrics.RecordRequest(route, r.Method, sw.statusCode, time.Since(start))
			}()
			next.ServeHTTP(sw, r)
		})
	}
}
