package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/goairix/gateway/config"
	"github.com/goairix/gateway/discovery"
)

// 所有 SSE 代理共享连接池，配置热更新重建代理时也复用已有连接。
// 只回收请求之间的空闲连接，不限制活跃 SSE 流的持续时间。
var sseTransport = &http.Transport{
	DisableCompression:  true,
	MaxIdleConns:        100,
	MaxIdleConnsPerHost: 100,
	IdleConnTimeout:     90 * time.Second,
}

// SSEProxy SSE 透明代理，支持 keepalive 心跳和客户端重连配置。
type SSEProxy struct{ defaults config.SSEConfig }

// Configure 设置独立使用 Forward 时的默认配置。
func (p *SSEProxy) Configure(cfg *config.SSEConfig) {
	if cfg != nil {
		p.defaults = *cfg
	}
}

// NewSSEProxy 创建 SSE 代理实例
func NewSSEProxy() *SSEProxy {
	return &SSEProxy{}
}

// Forward 将 SSE 请求转发到后端并实时推送给客户端。
// 后端可能返回 SSE 流（text/event-stream）或普通 HTTP 响应，
// 仅当后端实际返回 SSE 流时才注入 retry 和 keepalive。
func (p *SSEProxy) Forward(w http.ResponseWriter, r *http.Request, instance *discovery.ServiceInstance, stripPrefix bool, prefix string) {
	p.forward(w, r, instance, stripPrefix, prefix, &p.defaults)
}

func (p *SSEProxy) forward(w http.ResponseWriter, r *http.Request, instance *discovery.ServiceInstance, stripPrefix bool, prefix string, sseCfg *config.SSEConfig) {
	var retry int
	var keepalive time.Duration
	if sseCfg != nil {
		retry = sseCfg.Retry
		keepalive = sseCfg.Keepalive
	}

	target := &url.URL{
		Scheme: "http",
		Host:   instance.Addr(),
	}

	// 诊断用：记录流持续时间，以及读后端 / 写客户端两侧捕获到的真实错误。
	// ReverseProxy 在拷贝失败时会丢弃原始 error 并 panic(http.ErrAbortHandler)，
	// 这里在两端各包一层把错误截留下来，用于在 recover 中判定断开方向。
	start := time.Now()
	bodyCap := &errCapReadCloser{}
	sw := &syncResponseWriter{ResponseWriter: w, lineEnds: 2}

	proxy := &httputil.ReverseProxy{
		// FlushInterval = -1 表示每次写入后立即 Flush，专为 SSE/流式场景设计
		BufferPool:    &proxyBuffers,
		FlushInterval: -1,
		Transport:     sseTransport,
		Director: func(req *http.Request) {
			req.URL.Scheme = target.Scheme
			req.URL.Host = target.Host
			req.Host = target.Host
			if stripPrefix && prefix != "" {
				req.URL.Path = strings.TrimPrefix(req.URL.Path, prefix)
				if req.URL.Path == "" || req.URL.Path[0] != '/' {
					req.URL.Path = "/" + req.URL.Path
				}
			}
			// 禁止后端返回压缩内容
			req.Header.Del("Accept-Encoding")
		},
		ModifyResponse: func(resp *http.Response) error {
			// 包一层捕获读后端时的真实错误（如 connection reset = 后端断开）
			bodyCap.ReadCloser = resp.Body
			resp.Body = bodyCap
			ct := resp.Header.Get("Content-Type")
			if !strings.HasPrefix(ct, "text/event-stream") {
				return nil
			}
			if retry > 0 || keepalive > 0 {
				resp.ContentLength = -1
				resp.Header.Del("Content-Length")
			}
			if keepalive > 0 {
				sw.trackBoundary = true
				ctx, cancel := context.WithCancel(r.Context())
				done := make(chan struct{})
				go func() {
					defer close(done)
					sw.sendKeepalive(ctx, keepalive)
				}()
				bodyCap.stop = func() { cancel(); <-done }
			}
			return injectSSEHeaders(resp, retry)
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			slog.Error("SSE 后端请求失败", "error", err)
			http.Error(w, "后端服务不可用", http.StatusBadGateway)
		},
	}

	// SSE 是长连接流式响应，需要禁用 WriteTimeout/ReadTimeout 避免连接被提前关闭。
	// http.Server.WriteTimeout 会在每次请求处理期间设置写超时，
	// ResponseController.SetWriteDeadline(time.Time{}) 可以在 handler 内覆盖它。
	// 如果返回错误说明底层 conn 不支持（中间件未实现 Unwrap），需要排查中间件链。
	rc := http.NewResponseController(w)
	if err := rc.SetWriteDeadline(time.Time{}); err != nil {
		slog.Warn("SSE 禁用 WriteDeadline 失败，连接可能被 WriteTimeout 提前关闭",
			"error", err,
			"path", r.URL.Path,
		)
	}
	if err := rc.SetReadDeadline(time.Time{}); err != nil {
		slog.Debug("SSE 禁用 ReadDeadline 失败（非致命）", "error", err)
	}

	// 捕获 ReverseProxy 在拷贝失败时抛出的 http.ErrAbortHandler。
	// 先停 keepalive 协程并等待退出（确保 err 不再被并发写），再结合两侧错误与
	// context 状态判定断开方向、记录诊断日志，最后重新抛回 panic 交给标准库静默处理。
	defer func() {
		rec := recover()
		bodyCap.stopKeepalive()
		if rec != nil {
			if rec == http.ErrAbortHandler {
				p.logAbort(r, start, bodyCap.err, sw.err)
			}
			panic(rec)
		}
	}()

	proxy.ServeHTTP(sw, r)
}

// logAbort 根据读后端 / 写客户端两侧的错误与 context 状态，判定 SSE 流中断的方向并记录日志。
func (p *SSEProxy) logAbort(r *http.Request, start time.Time, readErr, writeErr error) {
	dur := time.Since(start)
	ctxErr := r.Context().Err()

	switch {
	case writeErr != nil:
		// 写客户端失败：客户端断开（broken pipe / connection reset by peer）
		slog.Info("SSE 客户端断开连接",
			"path", r.URL.Path,
			"duration", dur.String(),
			"write_error", writeErr.Error(),
			"ctx_error", ctxErr,
		)
	case errors.Is(ctxErr, context.Canceled):
		// context 被取消但没捕获到写错误：客户端主动取消请求
		slog.Info("SSE 客户端取消请求",
			"path", r.URL.Path,
			"duration", dur.String(),
		)
	case readErr != nil && !errors.Is(readErr, io.EOF):
		// 读后端失败（非正常 EOF）：后端服务异常断开
		slog.Warn("SSE 后端异常断开",
			"path", r.URL.Path,
			"duration", dur.String(),
			"read_error", readErr.Error(),
		)
	default:
		// 两侧都没截留到明确错误，输出已知信息供进一步排查
		slog.Warn("SSE 流中断（原因未明）",
			"path", r.URL.Path,
			"duration", dur.String(),
			"read_error", readErr,
			"write_error", writeErr,
			"ctx_error", ctxErr,
		)
	}
}

// injectSSEHeaders 在响应体前注入 retry 字段（retry <= 0 时不注入）
func injectSSEHeaders(resp *http.Response, retry int) error {
	if retry > 0 {
		// 将 retry 信息注入到响应体前面
		original := resp.Body
		resp.Body = &retryPrefixReader{
			prefix: []byte(fmt.Sprintf("retry: %d\n\n", retry)),
			reader: original,
		}
	}
	return nil
}

// sendKeepalive 只在 SSE 事件之间的静默期发送心跳。
func (sw *syncResponseWriter) sendKeepalive(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			// 仅在确实空闲（距上次写入 >= interval）时才发心跳，确保不会插进帧中间
			if err := sw.writeKeepalive(interval); err != nil {
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

// retryPrefixReader 在原始 reader 前面插入 retry 前缀
type retryPrefixReader struct {
	prefix []byte
	reader io.ReadCloser
	offset int
}

func (r *retryPrefixReader) Read(p []byte) (int, error) {
	if r.offset < len(r.prefix) {
		n := copy(p, r.prefix[r.offset:])
		r.offset += n
		return n, nil
	}
	return r.reader.Read(p)
}

func (r *retryPrefixReader) Close() error {
	return r.reader.Close()
}

// errCapReadCloser 包装后端响应体，截留读取过程中遇到的真实错误。
// 用于区分后端异常断开（connection reset）与正常结束（EOF）。
type errCapReadCloser struct {
	io.ReadCloser
	err  error
	stop func()
}

// ReverseProxy 在复制 trailer 前关闭 Body，此时心跳必须已停止写响应。
func (r *errCapReadCloser) Close() error {
	r.stopKeepalive()
	return r.ReadCloser.Close()
}

func (r *errCapReadCloser) stopKeepalive() {
	if r.stop != nil {
		r.stop()
		r.stop = nil
	}
}

func (r *errCapReadCloser) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if err != nil {
		r.err = err
	}
	return n, err
}

// syncResponseWriter 包装客户端 ResponseWriter，承担三件事：
//  1. 用 mutex 串行化代理写与 keepalive 写，避免并发写 ResponseWriter 导致 chunk 帧错乱；
//  2. 记录最近一次写入时间，供 keepalive 判定连接是否空闲（只在空闲期发心跳）；
//  3. 截留写入错误（如 broken pipe = 客户端断开），供断开方向诊断。
//
// 转发 Flush/Unwrap，保证 SSE 逐条刷新与 ResponseController 设置 deadline 仍然生效。
type syncResponseWriter struct {
	http.ResponseWriter
	mu            sync.Mutex
	err           error
	lastWrite     time.Time
	trackBoundary bool
	lineEnds      int
	prevCR        bool
}

func (w *syncResponseWriter) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.ResponseWriter.Write(b)
	w.lastWrite = time.Now()
	if w.trackBoundary {
		// 事件可能跨多次 Write，识别 LF、CR 和 CRLF 组成的空行。
		for _, c := range b[:n] {
			switch c {
			case '\r':
				w.lineEnds++
			case '\n':
				if !w.prevCR {
					w.lineEnds++
				}
			default:
				w.lineEnds = 0
			}
			w.prevCR = c == '\r'
		}
	}
	if err != nil {
		w.err = err
	}
	return n, err
}

// writeKeepalive 在锁内写出 keepalive 注释行并 Flush，与代理写互斥。
func (w *syncResponseWriter) writeKeepalive(interval time.Duration) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.lastWrite.IsZero() || time.Since(w.lastWrite) < interval || w.lineEnds < 2 {
		return nil
	}
	if _, err := io.WriteString(w.ResponseWriter, ": keepalive\n\n"); err != nil {
		w.err = err
		return err
	}
	w.lastWrite = time.Now()
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}

// WriteHeader 完成后才允许心跳写入，防止心跳抢先提交响应头。
func (w *syncResponseWriter) WriteHeader(code int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ResponseWriter.WriteHeader(code)
	if code >= 200 {
		w.lastWrite = time.Now()
	}
}

func (w *syncResponseWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *syncResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
