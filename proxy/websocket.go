package proxy

import (
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/goairix/gateway/config"
	"github.com/goairix/gateway/discovery"
	"github.com/gorilla/websocket"
)

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

// WebSocketProxy WebSocket 透明代理，支持心跳检测和连接数限制
type WebSocketProxy struct {
	mu       sync.Mutex
	defaults config.WebSocketConfig
	active   map[string]int
}

// NewWebSocketProxy 创建 WebSocket 代理实例
func NewWebSocketProxy() *WebSocketProxy {
	return &WebSocketProxy{}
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

// Forward 在客户端和后端之间建立 WebSocket 双向透传
func (p *WebSocketProxy) Forward(w http.ResponseWriter, r *http.Request, instance *discovery.ServiceInstance) {
	p.forward(w, r, instance, false, "", nil)
}

func (p *WebSocketProxy) forward(w http.ResponseWriter, r *http.Request, instance *discovery.ServiceInstance, stripPrefix bool, prefix string, cfg *config.WebSocketConfig) {
	heartbeat, admitted := p.acquire(prefix, cfg)
	if !admitted {
		http.Error(w, "连接数已达上限", http.StatusServiceUnavailable)
		return
	}
	defer p.release(prefix)

	// 升级客户端连接
	clientConn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		slog.Error("WebSocket 升级失败", "error", err)
		return
	}
	defer func() { _ = clientConn.Close() }()

	// 连接后端：保留原始查询串，并按需裁剪路径前缀
	backendPath := r.URL.Path
	if stripPrefix && prefix != "" {
		backendPath = strings.TrimPrefix(backendPath, prefix)
		if backendPath == "" || backendPath[0] != '/' {
			backendPath = "/" + backendPath
		}
	}
	backendURL := url.URL{
		Scheme:   "ws",
		Host:     instance.Addr(),
		Path:     backendPath,
		RawQuery: r.URL.RawQuery,
	}
	if backendPath == r.URL.Path {
		// 路径未裁剪时保留原始编码，避免校验文件名被重新编码。
		backendURL.RawPath = r.URL.RawPath
	}

	// 透传客户端请求头（剔除 WebSocket 握手相关的逐跳头，由 Dialer 自行生成）
	backendConn, resp, err := websocket.DefaultDialer.DialContext(r.Context(), backendURL.String(), filterWebSocketHeaders(r.Header))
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
	done := make(chan struct{})
	stop := sync.OnceFunc(func() {
		close(done)
		_ = clientConn.Close()
		_ = backendConn.Close()
	})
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

// 即使当前无限额，也要统计活跃连接，热更新后的限额才能覆盖已有连接。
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
// 剔除由 Dialer 自行生成的 WebSocket 握手头和逐跳头，避免重复导致握手失败
func filterWebSocketHeaders(src http.Header) http.Header {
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
	} {
		dst.Del(name)
	}
	return dst
}

// relay 在两个 WebSocket 连接之间转发消息
func relay(src, dst *websocket.Conn) {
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
		if _, err = io.Copy(writer, reader); err != nil {
			slog.Warn("WebSocket 消息转发失败", "error", err)
			return
		}
		if err = writer.Close(); err != nil {
			slog.Warn("WebSocket writer 关闭失败", "error", err)
			return
		}
	}
}
