package middleware

import (
	"bufio"
	"log/slog"
	"net"
	"net/http"
	"runtime/debug"
	"sync"
)

// recoveryResponseWriter 包装 http.ResponseWriter，记录 header 是否已发送
type recoveryResponseWriter struct {
	http.ResponseWriter
	once          sync.Once
	headerWritten bool
}

// WriteHeader 记录 header 已发送
func (w *recoveryResponseWriter) WriteHeader(code int) {
	w.once.Do(func() { w.headerWritten = true })
	w.ResponseWriter.WriteHeader(code)
}

// Write 隐式触发 WriteHeader(200)
func (w *recoveryResponseWriter) Write(b []byte) (int, error) {
	w.once.Do(func() { w.headerWritten = true })
	return w.ResponseWriter.Write(b)
}

// Flush 转发 Flush 调用，确保 SSE 等流式场景能逐条刷新
func (w *recoveryResponseWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		w.once.Do(func() { w.headerWritten = true })
		f.Flush()
	}
}

// Unwrap 支持 http.ResponseController 等标准库机制
func (w *recoveryResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// Hijack 转发 Hijack 调用，支持 WebSocket 升级等需要接管底层连接的场景
func (w *recoveryResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := w.ResponseWriter.(http.Hijacker); ok {
		conn, rw, err := hj.Hijack()
		if err == nil {
			w.once.Do(func() { w.headerWritten = true })
		}
		return conn, rw, err
	}
	return nil, nil, http.ErrNotSupported
}

// NewRecovery 创建 panic 恢复中间件，防止单个请求的 panic 导致服务崩溃
func NewRecovery() Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rw := &recoveryResponseWriter{ResponseWriter: w}
			defer func() {
				if err := recover(); err != nil {
					// http.ErrAbortHandler 是标准库哨兵 panic（如 SSE/反向代理在向客户端
					// 拷贝失败时主动中止），属正常控制流。重新抛回交给 net/http 静默处理，
					// 避免污染日志。具体断开原因由各代理（如 SSEProxy）自行记录诊断日志。
					if err == http.ErrAbortHandler {
						panic(err)
					}
					slog.ErrorContext(r.Context(), "请求处理发生 panic",
						"error", err,
						"path", r.URL.Path,
						"stack", string(debug.Stack()),
					)
					// 仅在 header 未发送时才尝试写入 500 响应
					if !rw.headerWritten {
						http.Error(w, "内部服务器错误", http.StatusInternalServerError)
					}
				}
			}()
			next.ServeHTTP(rw, r)
		})
	}
}
