package proxy

import (
	"context"
	"crypto/tls"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/goairix/gateway/internal/config"
	"github.com/goairix/gateway/internal/discovery"
	"github.com/goairix/gateway/internal/router"
	"github.com/gorilla/websocket"
)

const defaultWSMaxMessageBytes int64 = 16 << 20 // 16 MiB 单消息上限，防止恶意大帧 OOM

// WebSocketProxy WebSocket 透明代理，支持来源校验（防 CSWSH）、心跳检测、TLS 配置缓存、连接数限制与优雅关闭。
type WebSocketProxy struct {
	mu             sync.Mutex
	defaults       config.WebSocketConfig
	active         map[string]int
	allowedOrigins []string
	nextConnID     uint64
	conns          map[uint64]func()
	wg             sync.WaitGroup

	tlsMu      sync.RWMutex
	tlsConfigs map[discovery.TLSConfig]*tls.Config
}

// NewWebSocketProxy 创建 WebSocket 代理实例
func NewWebSocketProxy() *WebSocketProxy {
	return &WebSocketProxy{
		conns:      make(map[uint64]func()),
		tlsConfigs: make(map[discovery.TLSConfig]*tls.Config),
	}
}

// ResetTLSTransports 在配置热更新时清空缓存的 WebSocket 上游 TLS 配置，使证书轮换生效。
func (p *WebSocketProxy) ResetTLSTransports() {
	if p == nil {
		return
	}
	p.tlsMu.Lock()
	p.tlsConfigs = make(map[discovery.TLSConfig]*tls.Config)
	p.tlsMu.Unlock()
}

func (p *WebSocketProxy) tlsConfigFor(tlsCfg *discovery.TLSConfig) (*tls.Config, bool, error) {
	if tlsCfg == nil || (!tlsCfg.Enabled && tlsCfg.CAFile == "" && tlsCfg.CertFile == "" && tlsCfg.KeyFile == "" && tlsCfg.ServerName == "" && !tlsCfg.InsecureSkipVerify) {
		return nil, false, nil
	}
	key := *tlsCfg
	p.tlsMu.RLock()
	cached := p.tlsConfigs[key]
	p.tlsMu.RUnlock()
	if cached != nil {
		return cached, true, nil
	}
	built, err := tlsCfg.BuildTLSConfig()
	if err != nil {
		return nil, false, err
	}
	p.tlsMu.Lock()
	if p.tlsConfigs == nil {
		p.tlsConfigs = make(map[discovery.TLSConfig]*tls.Config)
	}
	if cached = p.tlsConfigs[key]; cached == nil {
		p.tlsConfigs[key] = built
		cached = built
	}
	p.tlsMu.Unlock()
	return cached, true, nil
}

// Configure 配置 WebSocket 代理参数（心跳间隔和最大连接数）
func (p *WebSocketProxy) Configure(cfg *config.WebSocketConfig) {
	if cfg == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.defaults = *cfg
}

// SetAllowedOrigins 配置允许建立 WebSocket 连接的 Origin 列表（与 CORS 配置保持一致）。
// 未配置时默认仅允许同源或无 Origin（非浏览器客户端）连接，防止跨站 WebSocket 劫持（CSWSH）。
func (p *WebSocketProxy) SetAllowedOrigins(origins []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.allowedOrigins = append([]string(nil), origins...)
}

func (p *WebSocketProxy) checkOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	p.mu.Lock()
	allowed := p.allowedOrigins
	p.mu.Unlock()

	for _, o := range allowed {
		if o == "*" || strings.EqualFold(o, origin) {
			return true
		}
	}
	// 默认同源校验（同时核对 Host 与 Scheme，防止 https 网关被 http 同域名 Origin 降级连接）
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	wantScheme := "http"
	if r.TLS != nil {
		wantScheme = "https"
	}
	return strings.EqualFold(u.Scheme, wantScheme) && strings.EqualFold(u.Host, r.Host)
}

// Shutdown 并发优雅关闭所有活跃的 WebSocket 隧道连接并等待其退出。
func (p *WebSocketProxy) Shutdown(ctx context.Context) error {
	p.mu.Lock()
	stops := make([]func(), 0, len(p.conns))
	for _, stop := range p.conns {
		stops = append(stops, stop)
	}
	p.mu.Unlock()
	var stopWG sync.WaitGroup
	for _, stop := range stops {
		stopWG.Go(stop)
	}

	done := make(chan struct{})
	go func() {
		stopWG.Wait()
		p.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Forward 在客户端和后端之间建立 WebSocket 双向透传
func (p *WebSocketProxy) Forward(w http.ResponseWriter, r *http.Request, instance *discovery.ServiceInstance) {
	p.forward(w, r, instance, false, "", nil, nil)
}

func (p *WebSocketProxy) forward(
	w http.ResponseWriter,
	r *http.Request,
	instance *discovery.ServiceInstance,
	stripPrefix bool,
	prefix string,
	cfg *config.WebSocketConfig,
	upstreamTLS *discovery.TLSConfig,
) {
	heartbeat, admitted := p.acquire(prefix, cfg)
	if !admitted {
		http.Error(w, "连接数已达上限", http.StatusServiceUnavailable)
		return
	}
	p.wg.Add(1)
	defer p.wg.Done()
	defer p.release(prefix)

	upgrader := websocket.Upgrader{
		CheckOrigin: p.checkOrigin,
	}

	clientConn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		slog.Error("WebSocket 升级失败", "error", err)
		return
	}
	defer func() { _ = clientConn.Close() }()
	clientConn.SetReadLimit(defaultWSMaxMessageBytes)

	scheme := "ws"
	dialer := *websocket.DefaultDialer
	dialer.HandshakeTimeout = 10 * time.Second
	tlsCfg, useTLS, tlsErr := p.tlsConfigFor(upstreamTLS)
	if tlsErr != nil {
		slog.Error("构建 WebSocket 上游 TLS 配置失败", "error", tlsErr)
		_ = clientConn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseInternalServerErr, "后端服务不可用"), time.Now().Add(time.Second))
		return
	}
	if useTLS {
		dialer.TLSClientConfig = tlsCfg
		scheme = "wss"
	} else if instance.Metadata["scheme"] == "https" || instance.Metadata["scheme"] == "wss" {
		scheme = "wss"
	}

	backendURL := url.URL{
		Scheme:     scheme,
		Host:       instance.Addr(),
		Path:       r.URL.Path,
		RawPath:    r.URL.RawPath,
		RawQuery:   r.URL.RawQuery,
		ForceQuery: r.URL.ForceQuery,
	}
	if stripPrefix {
		router.StripPathPrefix(&backendURL, prefix)
	}

	backendConn, resp, err := dialer.DialContext(r.Context(), backendURL.String(), filterWebSocketHeaders(r))
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		slog.Error("WebSocket 连接后端失败",
			"error", err,
			"addr", instance.Addr(),
			"backend_status", status,
		)
		_ = clientConn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseInternalServerErr, "后端服务不可用"), time.Now().Add(time.Second))
		return
	}
	backendConn.SetReadLimit(defaultWSMaxMessageBytes)

	done := make(chan struct{})
	stop := sync.OnceFunc(func() {
		close(done)
		_ = clientConn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseGoingAway, ""), time.Now().Add(200*time.Millisecond))
		_ = clientConn.Close()
		_ = backendConn.Close()
	})
	connID := p.trackConn(stop)
	defer p.untrackConn(connID)

	var workers sync.WaitGroup
	if heartbeat > 0 {
		pongWait := 2 * heartbeat
		_ = clientConn.SetReadDeadline(time.Now().Add(pongWait))
		clientConn.SetPongHandler(func(string) error {
			return clientConn.SetReadDeadline(time.Now().Add(pongWait))
		})
		workers.Go(func() {
			ticker := time.NewTicker(heartbeat)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					if err := clientConn.WriteControl(websocket.PingMessage, nil, time.Now().Add(heartbeat)); err != nil {
						stop()
						return
					}
				case <-done:
					return
				}
			}
		})
	}

	workers.Go(func() {
		defer stop()
		relay(backendConn, clientConn)
	})
	workers.Go(func() {
		defer stop()
		relay(clientConn, backendConn)
	})
	select {
	case <-done:
	case <-r.Context().Done():
		stop()
	}
	workers.Wait()
}

func (p *WebSocketProxy) trackConn(stop func()) uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conns == nil {
		p.conns = make(map[uint64]func())
	}
	p.nextConnID++
	id := p.nextConnID
	p.conns[id] = stop
	return id
}

func (p *WebSocketProxy) untrackConn(id uint64) {
	p.mu.Lock()
	delete(p.conns, id)
	p.mu.Unlock()
}

func (p *WebSocketProxy) acquire(prefix string, cfg *config.WebSocketConfig) (time.Duration, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if cfg == nil {
		cfg = &p.defaults
	}
	if cfg.MaxConnections > 0 && p.active[prefix] >= cfg.MaxConnections {
		return 0, false
	}
	if p.active == nil {
		p.active = make(map[string]int)
	}
	p.active[prefix]++
	return cfg.Heartbeat, true
}

func (p *WebSocketProxy) release(prefix string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.active[prefix]--
	if p.active[prefix] == 0 {
		delete(p.active, prefix)
	}
}

// filterWebSocketHeaders 复制客户端请求头用于后端握手，
// 剔除逐跳头、WebSocket 握手头以及不可信客户端伪造的 X-Forwarded-* 头，并写入真实转发信息。
func filterWebSocketHeaders(r *http.Request) http.Header {
	src := r.Header
	dst := src.Clone()
	for _, value := range src.Values("Connection") {
		for _, name := range strings.Split(value, ",") {
			dst.Del(strings.TrimSpace(name))
		}
	}
	for _, name := range []string{
		"Connection", "Upgrade", "Keep-Alive", "Proxy-Connection", "Proxy-Authenticate",
		"Proxy-Authorization", "TE", "Trailer", "Transfer-Encoding",
		"Sec-WebSocket-Key", "Sec-WebSocket-Version", "Sec-WebSocket-Extensions", "Sec-WebSocket-Protocol",
		"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto",
	} {
		dst.Del(name)
	}
	if clientIP, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && clientIP != "" {
		dst.Set("X-Forwarded-For", clientIP)
	}
	if r.Host != "" {
		dst.Set("X-Forwarded-Host", r.Host)
	}
	if r.TLS != nil {
		dst.Set("X-Forwarded-Proto", "https")
	} else {
		dst.Set("X-Forwarded-Proto", "http")
	}
	return dst
}

// relay 在两个 WebSocket 连接之间转发消息，复用 proxyBuffers 避免每帧分配 32 KiB 缓冲区。
func relay(src, dst *websocket.Conn) {
	buf := proxyBuffers.Get()
	defer proxyBuffers.Put(buf)
	for {
		messageType, reader, err := src.NextReader()
		if err != nil {
			_ = dst.WriteControl(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(100*time.Millisecond))
			return
		}
		writer, err := dst.NextWriter(messageType)
		if err != nil {
			return
		}
		if _, err = io.CopyBuffer(writer, reader, buf); err != nil {
			slog.Warn("WebSocket 消息转发失败", "error", err)
			return
		}
		if err = writer.Close(); err != nil {
			slog.Warn("WebSocket writer 关闭失败", "error", err)
			return
		}
	}
}
