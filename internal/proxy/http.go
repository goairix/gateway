package proxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sync"
	"time"

	"github.com/goairix/gateway/internal/discovery"
	"github.com/goairix/gateway/internal/config"
	"github.com/goairix/gateway/internal/router"
)

const (
	copyBufferSize    = 32 * 1024
	maxRetryBodyBytes = 1 << 20 // 允许自动重放 PUT 请求体的最大字节数（1 MiB）
)

type copyBufferPool struct{ pool sync.Pool }

var proxyBuffers = copyBufferPool{pool: sync.Pool{New: func() any { return new([copyBufferSize]byte) }}}

func (p *copyBufferPool) Get() []byte { return p.pool.Get().(*[copyBufferSize]byte)[:] }

func (p *copyBufferPool) Put(buf []byte) { p.pool.Put((*[copyBufferSize]byte)(buf)) }

// defaultHTTPTransport 为 HTTP 反向代理提供高性能连接池，避免 http.DefaultTransport
// 默认 MaxIdleConnsPerHost=2 在高并发下造成大量短连接和 TIME_WAIT 耗尽。
var defaultHTTPTransport = &http.Transport{
	Proxy: http.ProxyFromEnvironment,
	DialContext: (&net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
	}).DialContext,
	ForceAttemptHTTP2:     true,
	MaxIdleConns:          1024,
	MaxIdleConnsPerHost:   128,
	MaxConnsPerHost:       0,
	IdleConnTimeout:       90 * time.Second,
	TLSHandshakeTimeout:   5 * time.Second,
	ExpectContinueTimeout: 1 * time.Second,
}

// InstanceSelector 按需选择下一个可用后端实例（用于重试切换实例与熔断绕开故障节点）。
type InstanceSelector func(excludeIDs map[string]struct{}) (*discovery.ServiceInstance, func(), error)

// HTTPProxy HTTP 反向代理（基于 ReverseProxy.Rewrite 防 X-Forwarded-* 伪造，支持专用连接池、重试与熔断）。
type HTTPProxy struct {
	transport *http.Transport
	breakers  *BreakerPool

	tlsMu         sync.RWMutex
	tlsTransports map[discovery.TLSConfig]*http.Transport
}

// NewHTTPProxy 创建 HTTP 反向代理实例
func NewHTTPProxy() *HTTPProxy {
	return &HTTPProxy{
		transport:     defaultHTTPTransport,
		breakers:      NewBreakerPool(),
		tlsTransports: make(map[discovery.TLSConfig]*http.Transport),
	}
}

// CircuitBreakerSnapshots 返回所有实例级熔断器的实时状态快照。
func (p *HTTPProxy) CircuitBreakerSnapshots() []BreakerSnapshot {
	if p == nil || p.breakers == nil {
		return nil
	}
	return p.breakers.Snapshot()
}

// ResetTLSTransports 在配置热更新时清空并关闭旧 TLS 连接池，确保证书轮换生效且不泄漏空闲连接。
func (p *HTTPProxy) ResetTLSTransports() {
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

func (p *HTTPProxy) transportFor(tlsCfg *discovery.TLSConfig) (*http.Transport, string, error) {
	if tlsCfg == nil || (!tlsCfg.Enabled && tlsCfg.CAFile == "" && tlsCfg.CertFile == "" && tlsCfg.KeyFile == "" && tlsCfg.ServerName == "" && !tlsCfg.InsecureSkipVerify) {
		return p.transport, "http", nil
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
	tr = p.transport.Clone()
	tr.TLSClientConfig = built
	p.tlsTransports[key] = tr
	return tr, "https", nil
}

// Forward 将单个请求转发到指定后端服务实例。
func (p *HTTPProxy) Forward(w http.ResponseWriter, r *http.Request, instance *discovery.ServiceInstance, stripPrefix bool, prefix string) {
	p.forward(w, r, nil, instance, stripPrefix, prefix, nil)
}

func (p *HTTPProxy) forward(
	w http.ResponseWriter,
	r *http.Request,
	route *config.RouteConfig,
	instance *discovery.ServiceInstance,
	stripPrefix bool,
	prefix string,
	selectNext InstanceSelector,
) {
	var upstreamTLS *discovery.TLSConfig
	if route != nil {
		upstreamTLS = route.UpstreamTLS
	}
	baseTransport, scheme, err := p.transportFor(upstreamTLS)
	if err != nil {
		slog.Error("构建上游 TLS 传输层失败", "error", err)
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	if instance.Metadata["scheme"] == "https" {
		scheme = "https"
	}

	retryCount := 0
	var retryConditions []string
	var cbCfg *config.CircuitBreakerConfig
	serviceName := ""
	if route != nil {
		if route.Retry.Count > 0 && len(route.Retry.Conditions) > 0 && isIdempotent(r.Method) {
			retryCount = route.Retry.Count
			retryConditions = route.Retry.Conditions
		}
		if route.CircuitBreaker != nil && route.CircuitBreaker.Enabled {
			cbCfg = route.CircuitBreaker
		}
		serviceName = route.Service
	}
	if resolved, ok := r.Context().Value(resolvedServiceKey{}).(string); ok && resolved != "" {
		serviceName = resolved
	}
	if serviceName == "" {
		serviceName = instance.Name
	}

	// 若开启重试且方法可能带请求体（如 PUT），小请求体提前缓冲以便安全重放；
	// 超大请求体无损拼回未读流并禁用重试，严防静默截断或 OOM。
	var replayBody []byte
	if retryCount > 0 && r.Body != nil && r.Body != http.NoBody && r.Method == http.MethodPut {
		origBody := r.Body
		data, readErr := io.ReadAll(io.LimitReader(origBody, maxRetryBodyBytes+1))
		if readErr != nil {
			_ = origBody.Close()
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if int64(len(data)) <= maxRetryBodyBytes {
			_ = origBody.Close()
			replayBody = data
			r.Body = io.NopCloser(bytes.NewReader(replayBody))
			r.GetBody = func() (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(replayBody)), nil
			}
		} else {
			// 超过缓冲上限，无损拼回已读前缀与原底层流，并禁用重试
			r.Body = struct {
				io.Reader
				io.Closer
			}{
				Reader: io.MultiReader(bytes.NewReader(data), origBody),
				Closer: origBody,
			}
			retryCount = 0
		}
	}

	var rt http.RoundTripper = baseTransport
	if retryCount > 0 || cbCfg != nil {
		rt = &resilientRoundTripper{
			base:            baseTransport,
			scheme:          scheme,
			service:         serviceName,
			initial:         instance,
			selectNext:      selectNext,
			retryCount:      retryCount,
			retryConditions: retryConditions,
			cbCfg:           cbCfg,
			breakers:        p.breakers,
		}
	}

	target := &url.URL{
		Scheme: scheme,
		Host:   instance.Addr(),
	}

	rp := &httputil.ReverseProxy{
		Transport:  rt,
		BufferPool: &proxyBuffers,
		ErrorHandler: func(w http.ResponseWriter, req *http.Request, err error) {
			if errors.Is(err, ErrCircuitOpen) {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if errors.Is(req.Context().Err(), context.DeadlineExceeded) {
				w.WriteHeader(http.StatusGatewayTimeout)
				return
			}
			slog.Error("HTTP 后端请求失败", "error", err)
			w.WriteHeader(http.StatusBadGateway)
		},
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = target.Host
			// 使用标准库 SetXForwarded 自动清理不可信客户端伪造的 X-Forwarded-* 并写入真实值。
			pr.SetXForwarded()
			if stripPrefix {
				router.StripPathPrefix(pr.Out.URL, prefix)
			}
		},
	}

	rp.ServeHTTP(w, r)
}

// resilientRoundTripper 为 HTTP 反向代理透明提供按实例熔断保护与幂等请求自动重试。
type resilientRoundTripper struct {
	base            http.RoundTripper
	scheme          string
	service         string
	initial         *discovery.ServiceInstance
	selectNext      InstanceSelector
	retryCount      int
	retryConditions []string
	cbCfg           *config.CircuitBreakerConfig
	breakers        *BreakerPool
}

func (rt *resilientRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	maxAttempts := 1 + rt.retryCount
	current := rt.initial
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()

	var tried map[string]struct{}
	var lastResp *http.Response
	var lastErr error

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			if ctxErr := req.Context().Err(); ctxErr != nil {
				lastErr = ctxErr
				break
			}
			// 若可重放请求体，为本次重试重置 Body。
			if req.GetBody != nil {
				bodyCopy, err := req.GetBody()
				if err != nil {
					lastErr = err
					break
				}
				req.Body = bodyCopy
			}
			// 尝试切换到尚未失败的实例；无其他实例时在当前实例重试。
			if rt.selectNext != nil {
				nextInst, nextRelease, err := rt.selectNext(tried)
				if err == nil && nextInst != nil {
					if release != nil {
						release()
					}
					current = nextInst
					release = nextRelease
				}
			}
			backoff := time.Duration(attempt) * 20 * time.Millisecond
			timer := time.NewTimer(backoff)
			select {
			case <-req.Context().Done():
				timer.Stop()
				return nil, req.Context().Err()
			case <-timer.C:
			}
		}

		if maxAttempts > 1 || rt.selectNext != nil {
			if tried == nil {
				tried = make(map[string]struct{}, maxAttempts+1)
			}
			tried[current.ID] = struct{}{}
		}

		var cb *CircuitBreaker
		if rt.cbCfg != nil && rt.breakers != nil {
			cb = rt.breakers.Get(rt.service, current.EffectiveControlID(), rt.cbCfg.Threshold, rt.cbCfg.Timeout)
			if err := cb.Allow(); err != nil {
				lastErr = err
				// 当前实例已熔断，若有其他可用实例则尝试切换；否则直接返回 ErrCircuitOpen。
				if rt.selectNext != nil && attempt < maxAttempts-1 {
					continue
				}
				if rt.selectNext != nil && maxAttempts == 1 {
					// 未开启重试但开启熔断时，允许故障转移一次寻找健康实例。
					if altInst, altRelease, selErr := rt.selectNext(tried); selErr == nil && altInst != nil {
						altCB := rt.breakers.Get(rt.service, altInst.EffectiveControlID(), rt.cbCfg.Threshold, rt.cbCfg.Timeout)
						if altCB.Allow() == nil {
							if release != nil {
								release()
							}
							current = altInst
							release = altRelease
							cb = altCB
						} else {
							if altRelease != nil {
								altRelease()
							}
							break
						}
					} else {
						break
					}
				} else {
					break
				}
			}
		}

		// 单次尝试（无重试）直接复用 ReverseProxy 已构造的出站 req，避免热路径二次深度 Clone Header。
		attemptReq := req
		if maxAttempts > 1 {
			attemptReq = req.Clone(req.Context())
		}
		attemptReq.URL.Scheme = rt.scheme
		if current.Metadata["scheme"] == "https" {
			attemptReq.URL.Scheme = "https"
		}
		attemptReq.URL.Host = current.Addr()
		attemptReq.Host = current.Addr()

		resp, err := rt.doAttempt(attemptReq, cb)
		statusCode := 0
		if resp != nil {
			statusCode = resp.StatusCode
		}

		if attempt < maxAttempts-1 && ShouldRetry(req.Method, statusCode, err, rt.retryConditions) && req.Context().Err() == nil {
			if resp != nil && resp.Body != nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				_ = resp.Body.Close()
			}
			lastResp = nil
			lastErr = err
			if lastErr == nil {
				lastErr = errors.New("upstream returned retryable status")
			}
			continue
		}

		return resp, err
	}

	if lastResp == nil && lastErr == nil {
		lastErr = errors.New("upstream request aborted before response")
	}
	return lastResp, lastErr
}

func (rt *resilientRoundTripper) doAttempt(req *http.Request, cb *CircuitBreaker) (*http.Response, error) {
	recorded := false
	if cb != nil {
		defer func() {
			if !recorded {
				cb.ReleaseProbe()
			}
		}()
	}
	resp, err := rt.base.RoundTrip(req)
	statusCode := 0
	if resp != nil {
		statusCode = resp.StatusCode
	}
	if cb != nil {
		// 客户端主动断连（context.Canceled）不计入上游故障，防止恶意断连触发熔断 DoS。
		if errors.Is(err, context.Canceled) && errors.Is(req.Context().Err(), context.Canceled) {
			cb.ReleaseProbe()
			recorded = true
		} else if err != nil || statusCode >= 500 {
			cb.RecordFailure()
			recorded = true
		} else {
			cb.RecordSuccess()
			recorded = true
		}
	}
	return resp, err
}
