package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/goairix/gateway/internal/discovery"
	"github.com/goairix/gateway/internal/config"
	"github.com/goairix/gateway/internal/router"
)

// 所有 SSE 代理共享连接池，配置热更新重建代理时也复用已有连接。
// 为建连和首包响应头配置明确超时以防挂起上游泄漏 goroutine，同时不限制活跃 SSE 流的持续时间。
var sseTransport = &http.Transport{
	Proxy: http.ProxyFromEnvironment,
	DialContext: (&net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
	}).DialContext,
	TLSHandshakeTimeout:   5 * time.Second,
	ResponseHeaderTimeout: 30 * time.Second,
	DisableCompression:    true,
	MaxIdleConns:          256,
	MaxIdleConnsPerHost:   100,
	IdleConnTimeout:       90 * time.Second,
}

// SSEProxy SSE 透明代理，支持 keepalive 心跳、客户端重连配置与缓存的 TLS 连接池。
type SSEProxy struct {
	mu            sync.RWMutex
	defaults      config.SSEConfig
	streamCtx     context.Context
	tlsMu         sync.RWMutex
	tlsTransports map[discovery.TLSConfig]*http.Transport
}

// SetStreamContext 绑定停机取消上下文，使优雅关闭时可独立中止长连接 SSE 而不打断普通 HTTP 请求排空。
func (p *SSEProxy) SetStreamContext(ctx context.Context) {
	p.mu.Lock()
	p.streamCtx = ctx
	p.mu.Unlock()
}

// Configure 设置独立使用 Forward 时的默认配置（并发安全）。
func (p *SSEProxy) Configure(cfg *config.SSEConfig) {
	if cfg == nil {
		return
	}
	p.mu.Lock()
	p.defaults = *cfg
	p.mu.Unlock()
}

// NewSSEProxy 创建 SSE 代理实例
func NewSSEProxy() *SSEProxy {
	return &SSEProxy{
		tlsTransports: make(map[discovery.TLSConfig]*http.Transport),
	}
}

// ResetTLSTransports 在配置热更新时清空并关闭旧 SSE TLS 连接池。
func (p *SSEProxy) ResetTLSTransports() {
	if p == nil {
		return
	}
	p.tlsMu.Lock()
	old := p.tlsTransports
	p.tlsTransports = make(map[discovery.TLSConfig]*http.Transport)
	p.tlsMu.Unlock()
	for _, tr := range old {
		tr.CloseIdleConnections()
	}
}

func (p *SSEProxy) transportFor(tlsCfg *discovery.TLSConfig) (*http.Transport, string, error) {
	if tlsCfg == nil || (!tlsCfg.Enabled && tlsCfg.CAFile == "" && tlsCfg.CertFile == "" && tlsCfg.KeyFile == "" && tlsCfg.ServerName == "" && !tlsCfg.InsecureSkipVerify) {
		return sseTransport, "http", nil
	}
	key := *tlsCfg
	p.tlsMu.RLock()
	tr := p.tlsTransports[key]
	p.tlsMu.RUnlock()
	if tr != nil {
		return tr, "https", nil
	}
	built, err := tlsCfg.BuildTLSConfig()
	if err != nil {
		return nil, "", err
	}
	p.tlsMu.Lock()
	defer p.tlsMu.Unlock()
	if tr = p.tlsTransports[key]; tr != nil {
		return tr, "https", nil
	}
	tr = sseTransport.Clone()
	tr.TLSClientConfig = built
	p.tlsTransports[key] = tr
	return tr, "https", nil
}

// Forward 将 SSE 请求转发到后端并实时推送给客户端。
// 后端可能返回 SSE 流（text/event-stream）或普通 HTTP 响应，
// 仅当后端实际返回 SSE 流时才注入 retry 和 keepalive。
func (p *SSEProxy) Forward(w http.ResponseWriter, r *http.Request, instance *discovery.ServiceInstance, stripPrefix bool, prefix string) {
	p.mu.RLock()
	cfg := p.defaults
	p.mu.RUnlock()
	p.forward(w, r, instance, stripPrefix, prefix, &cfg, nil)
}

func (p *SSEProxy) forward(w http.ResponseWriter, r *http.Request, instance *discovery.ServiceInstance, stripPrefix bool, prefix string, sseCfg *config.SSEConfig, upstreamTLS *discovery.TLSConfig) {
	var retry int
	var keepalive time.Duration
	if sseCfg != nil {
		retry = sseCfg.Retry
		keepalive = sseCfg.Keepalive
	}

	tr, scheme, err := p.transportFor(upstreamTLS)
	if err != nil {
		slog.Error("构建 SSE 上游 TLS 配置失败", "error", err)
		http.Error(w, "后端服务不可用", http.StatusBadGateway)
		return
	}
	if instance.Metadata["scheme"] == "https" {
		scheme = "https"
	}

	p.mu.RLock()
	streamCtx := p.streamCtx
	p.mu.RUnlock()
	if streamCtx != nil {
		sseReqCtx, sseCancel := context.WithCancel(r.Context())
		stopAfter := context.AfterFunc(streamCtx, sseCancel)
		defer func() {
			stopAfter()
			sseCancel()
		}()
		r = r.WithContext(sseReqCtx)
	}

	target := &url.URL{
		Scheme: scheme,
		Host:   instance.Addr(),
	}

	start := time.Now()
	bodyCap := &errCapReadCloser{}
	sw := &syncResponseWriter{ResponseWriter: w, lineEnds: 2}

	rp := &httputil.ReverseProxy{
		BufferPool:    &proxyBuffers,
		FlushInterval: -1,
		Transport:     tr,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = target.Host
			pr.SetXForwarded()
			if stripPrefix {
				router.StripPathPrefix(pr.Out.URL, prefix)
			}
			// 禁止后端返回压缩内容，保证 SSE 实时分帧推送
			pr.Out.Header.Del("Accept-Encoding")
		},
		ModifyResponse: func(resp *http.Response) error {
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

	rp.ServeHTTP(sw, r)
}

func (p *SSEProxy) logAbort(r *http.Request, start time.Time, readErr, writeErr error) {
	dur := time.Since(start)
	ctxErr := r.Context().Err()

	switch {
	case writeErr != nil:
		slog.Info("SSE 客户端断开连接",
			"path", r.URL.Path,
			"duration", dur.String(),
			"write_error", writeErr.Error(),
			"ctx_error", ctxErr,
		)
	case errors.Is(ctxErr, context.Canceled):
		slog.Info("SSE 客户端取消请求",
			"path", r.URL.Path,
			"duration", dur.String(),
		)
	case readErr != nil && !errors.Is(readErr, io.EOF):
		slog.Warn("SSE 后端异常断开",
			"path", r.URL.Path,
			"duration", dur.String(),
			"read_error", readErr.Error(),
		)
	default:
		slog.Warn("SSE 流中断（原因未明）",
			"path", r.URL.Path,
			"duration", dur.String(),
			"read_error", readErr,
			"write_error", writeErr,
			"ctx_error", ctxErr,
		)
	}
}

func injectSSEHeaders(resp *http.Response, retry int) error {
	if retry > 0 {
		original := resp.Body
		resp.Body = &retryPrefixReader{
			prefix: []byte(fmt.Sprintf("retry: %d\n\n", retry)),
			reader: original,
		}
	}
	return nil
}

func (sw *syncResponseWriter) sendKeepalive(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if err := sw.writeKeepalive(interval); err != nil {
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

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

type errCapReadCloser struct {
	io.ReadCloser
	err  error
	stop func()
}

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
