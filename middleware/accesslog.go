package middleware

import (
	"bufio"
	"log/slog"
	"net"
	"net/http"
	"time"
)

// statusWriter 包装 ResponseWriter 以捕获响应状态码
type statusWriter struct {
	http.ResponseWriter
	statusCode  int
	wroteHeader bool
}

func (sw *statusWriter) WriteHeader(code int) {
	if !sw.wroteHeader && (code == http.StatusSwitchingProtocols || code >= 200) {
		sw.statusCode = code
		sw.wroteHeader = true
	}
	sw.ResponseWriter.WriteHeader(code)
}

func (sw *statusWriter) Write(body []byte) (int, error) {
	if !sw.wroteHeader {
		sw.statusCode = http.StatusOK
		sw.wroteHeader = true
	}
	return sw.ResponseWriter.Write(body)
}

// Flush 转发 Flush 调用，确保 SSE 等流式场景能逐条刷新
func (sw *statusWriter) Flush() {
	if f, ok := sw.ResponseWriter.(http.Flusher); ok {
		if !sw.wroteHeader {
			sw.statusCode = http.StatusOK
			sw.wroteHeader = true
		}
		f.Flush()
	}
}

// Unwrap 允许 http.ResponseController 等机制访问底层 ResponseWriter
func (sw *statusWriter) Unwrap() http.ResponseWriter {
	return sw.ResponseWriter
}

// Hijack 转发 Hijack 调用，支持 WebSocket 升级等需要接管底层连接的场景
func (sw *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := sw.ResponseWriter.(http.Hijacker); ok {
		conn, rw, err := hj.Hijack()
		if err == nil && !sw.wroteHeader {
			// WebSocket upgrader 直接写入接管的连接，未调用 WriteHeader。
			sw.statusCode = http.StatusSwitchingProtocols
			sw.wroteHeader = true
		}
		return conn, rw, err
	}
	return nil, nil, http.ErrNotSupported
}

// NewAccessLog 创建访问日志中间件，记录每个请求的方法、路径、状态码和耗时
func NewAccessLog() Middleware {
	return NewAccessLogWithTraffic(nil)
}

// TrafficObserver receives one start and one completion for each request, including streaming responses.
type TrafficObserver interface {
	RequestStarted()
	RequestFinished(code int, end time.Time, elapsed time.Duration)
}

// NewAccessLogWithTraffic shares the access log's status writer and timing with the node traffic counters.
func NewAccessLogWithTraffic(observer TrafficObserver) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			sw := &statusWriter{ResponseWriter: w, statusCode: http.StatusOK}
			var elapsed time.Duration
			func() {
				if observer != nil {
					observer.RequestStarted()
				}
				defer func() {
					end := time.Now()
					elapsed = end.Sub(start)
					if observer != nil {
						observer.RequestFinished(sw.statusCode, end, elapsed)
					}
				}()
				next.ServeHTTP(sw, r)
			}()
			slog.InfoContext(r.Context(), "访问日志",
				"method", r.Method,
				"path", r.URL.Path,
				"status", sw.statusCode,
				"latency_ms", elapsed.Milliseconds(),
				"client_ip", r.RemoteAddr,
			)
		})
	}
}
