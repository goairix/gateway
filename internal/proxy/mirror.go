package proxy

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/goairix/gateway/discovery"
	"github.com/goairix/gateway/internal/config"
	"github.com/goairix/gateway/internal/router"
)

const (
	defaultMirrorTimeout       = 3 * time.Second
	defaultMirrorMaxConcurrent = 64
	defaultMirrorMaxBodySize   = 1 << 20 // 1 MiB
)

// Mirrorer 异步旁路流量镜像器，使用独立超时、并发信号量与有界请求体缓冲，绝不阻塞主链路。
type Mirrorer struct {
	transport *http.Transport
	sem       chan struct{}
	timeout   time.Duration
	maxBody   int64
	wg        sync.WaitGroup
}

// NewMirrorer 创建流量镜像器。
func NewMirrorer(cfg config.MirrorConfig) *Mirrorer {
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
		transport: defaultHTTPTransport,
		sem:       make(chan struct{}, maxConc),
		timeout:   timeout,
		maxBody:   maxBody,
	}
}

// Wait 等待所有在途异步镜像请求结束（供测试或优雅停机使用）。
func (m *Mirrorer) Wait() {
	m.wg.Wait()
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
		data, err := io.ReadAll(io.LimitReader(r.Body, m.maxBody+1))
		if err != nil {
			<-m.sem
			return
		}
		if int64(len(data)) > m.maxBody {
			// 超出镜像请求体缓冲上限，把已读字节无缝拼回主请求体并放弃镜像。
			origBody := r.Body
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
		_ = r.Body.Close()
		bodyCopy = data
		r.Body = io.NopCloser(bytes.NewReader(data))
	}

	scheme := "http"
	if target.Metadata["scheme"] == "https" {
		scheme = "https"
	}
	outURL := *r.URL
	outURL.Scheme = scheme
	outURL.Host = target.Addr()
	if route.StripPrefix {
		router.StripPathPrefix(&outURL, route.Prefix)
	}

	headers := r.Header.Clone()
	headers.Set("X-Gateway-Mirror", "true")
	method := r.Method

	m.wg.Add(1)
	go func(u url.URL, hdr http.Header, body []byte) {
		defer m.wg.Done()
		defer func() { <-m.sem }()

		ctx, cancel := context.WithTimeout(context.Background(), m.timeout)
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
