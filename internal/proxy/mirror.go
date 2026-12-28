package proxy

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/goairix/gateway/internal/discovery"
	"github.com/goairix/gateway/internal/config"
	"github.com/goairix/gateway/internal/router"
)

const (
	defaultMirrorTimeout       = 3 * time.Second
	defaultMirrorMaxConcurrent = 64
	defaultMirrorMaxBodySize   = 1 << 20 // 1 MiB
)

var mirrorHopByHopHeaders = []string{
	"Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
	"Expect",
	"Content-Length",
}

// Mirrorer 异步旁路流量镜像器，使用独立超时、并发信号量与有界请求体缓冲，绝不阻塞主链路。
type Mirrorer struct {
	transport *http.Transport
	baseCtx   context.Context
	sem       chan struct{}
	timeout   time.Duration
	maxBody   int64
	wg        sync.WaitGroup
}

// NewMirrorer 创建流量镜像器。
func NewMirrorer(cfg config.MirrorConfig) *Mirrorer {
	return NewMirrorerWithContext(context.Background(), cfg, nil)
}

// NewMirrorerWithContext 创建绑定生命周期与可选自定义传输层的流量镜像器。
func NewMirrorerWithContext(baseCtx context.Context, cfg config.MirrorConfig, transport *http.Transport) *Mirrorer {
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	if transport == nil {
		transport = defaultHTTPTransport
	}
	maxConc := cfg.MaxConcurrent
	if maxConc <= 0 {
		maxConc = defaultMirrorMaxConcurrent
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultMirrorTimeout
	}
	maxBody := cfg.MaxBodySize
	if maxBody <= 0 {
		maxBody = defaultMirrorMaxBodySize
	}
	return &Mirrorer{
		transport: transport,
		baseCtx:   baseCtx,
		sem:       make(chan struct{}, maxConc),
		timeout:   timeout,
		maxBody:   maxBody,
	}
}

// Wait 等待所有在途异步镜像请求结束（供测试或优雅停机使用）。
func (m *Mirrorer) Wait() {
	m.wg.Wait()
}

// WaitContext 在给定超时内等待在途异步镜像请求完成。
func (m *Mirrorer) WaitContext(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// MaybeMirror 按采样比例异步复制请求发送至影子实例；不会修改主响应，也不会阻塞主链路。
func (m *Mirrorer) MaybeMirror(r *http.Request, route *config.RouteConfig, target *discovery.ServiceInstance) {
	if m == nil || route == nil || route.Mirror == nil || target == nil {
		return
	}
	ratio := route.Mirror.Ratio
	if ratio <= 0 {
		return
	}
	if ratio < 1 && rand.Float64() >= ratio {
		return
	}
	if RequestProtocol(r, route.Type) != "http" {
		return
	}

	// 非阻塞占槽：若影子后端拥塞导致并发槽已满，直接丢弃镜像请求，严防拖慢主链路。
	select {
	case m.sem <- struct{}{}:
	default:
		return
	}

	var bodyCopy []byte
	if r.Body != nil && r.Body != http.NoBody {
		origBody := r.Body
		data, err := io.ReadAll(io.LimitReader(origBody, m.maxBody+1))
		if err != nil {
			// 读取异常时把已读字节与原流拼回主请求体（不吞错误也不截断），并放弃镜像。
			r.Body = struct {
				io.Reader
				io.Closer
			}{
				Reader: io.MultiReader(bytes.NewReader(data), origBody),
				Closer: origBody,
			}
			<-m.sem
			return
		}
		if int64(len(data)) > m.maxBody {
			// 超出镜像请求体缓冲上限，把已读字节无缝拼回主请求体并放弃镜像。
			r.Body = struct {
				io.Reader
				io.Closer
			}{
				Reader: io.MultiReader(bytes.NewReader(data), origBody),
				Closer: origBody,
			}
			<-m.sem
			return
		}
		_ = origBody.Close()
		bodyCopy = data
		r.Body = io.NopCloser(bytes.NewReader(data))
	}

	scheme := "http"
	if (route.UpstreamTLS != nil && route.UpstreamTLS.Enabled) || target.Metadata["scheme"] == "https" {
		scheme = "https"
	}
	outURL := *r.URL
	outURL.Scheme = scheme
	outURL.Host = target.Addr()
	if route.StripPrefix {
		router.StripPathPrefix(&outURL, route.Prefix)
	}

	headers := sanitizeMirrorHeaders(r)
	method := r.Method

	m.wg.Add(1)
	go func(u url.URL, hdr http.Header, body []byte) {
		defer m.wg.Done()
		defer func() { <-m.sem }()

		ctx, cancel := context.WithTimeout(m.baseCtx, m.timeout)
		defer cancel()

		var bodyReader io.Reader
		if len(body) > 0 {
			bodyReader = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, u.String(), bodyReader)
		if err != nil {
			slog.Debug("构造镜像请求失败", "error", err)
			return
		}
		req.Header = hdr
		req.Host = u.Host

		resp, err := m.transport.RoundTrip(req)
		if err != nil {
			slog.Debug("流量镜像请求失败", "service", route.Mirror.Service, "error", err)
			return
		}
		if resp.Body != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
			_ = resp.Body.Close()
		}
	}(outURL, headers, bodyCopy)
}

func sanitizeMirrorHeaders(r *http.Request) http.Header {
	headers := r.Header.Clone()
	// 清除 Connection 声明的自定义逐跳头与标准逐跳头，避免污染影子请求传输层
	for _, connVal := range headers.Values("Connection") {
		for _, field := range strings.Split(connVal, ",") {
			if f := strings.TrimSpace(field); f != "" {
				headers.Del(f)
			}
		}
	}
	for _, h := range mirrorHopByHopHeaders {
		headers.Del(h)
	}
	// 清除不可信客户端伪造的 X-Forwarded-* 并写入真实来源信息
	headers.Del("X-Forwarded-For")
	headers.Del("X-Forwarded-Host")
	headers.Del("X-Forwarded-Proto")
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && host != "" {
		headers.Set("X-Forwarded-For", host)
	}
	if r.Host != "" {
		headers.Set("X-Forwarded-Host", r.Host)
	}
	if r.TLS != nil {
		headers.Set("X-Forwarded-Proto", "https")
	} else {
		headers.Set("X-Forwarded-Proto", "http")
	}
	headers.Set("X-Gateway-Mirror", "true")
	return headers
}
