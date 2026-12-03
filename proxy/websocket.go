package proxy

import (
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/dysodeng/gateway/config"
	"github.com/dysodeng/gateway/discovery"
	"github.com/gorilla/websocket"
)

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

// WebSocketProxy WebSocket 透明代理，支持心跳检测和连接数限制
type WebSocketProxy struct {
	activeConns atomic.Int64
	maxConns    int
	heartbeat   time.Duration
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
	p.heartbeat = cfg.Heartbeat
	p.maxConns = cfg.MaxConnections
}

// Forward 在客户端和后端之间建立 WebSocket 双向透传
func (p *WebSocketProxy) Forward(w http.ResponseWriter, r *http.Request, instance *discovery.ServiceInstance) {
	p.forward(w, r, instance, false, "")
}

func (p *WebSocketProxy) forward(w http.ResponseWriter, r *http.Request, instance *discovery.ServiceInstance, stripPrefix bool, prefix string) {
	// 连接数限制检查
	if p.maxConns > 0 {
		current := p.activeConns.Add(1)
		if current > int64(p.maxConns) {
			p.activeConns.Add(-1)
			http.Error(w, "连接数已达上限", http.StatusServiceUnavailable)
			return
		}
		defer p.activeConns.Add(-1)
	}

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
	backendConn, resp, err := websocket.DefaultDialer.Dial(backendURL.String(), filterWebSocketHeaders(r.Header))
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
		_ = clientConn.WriteMessage(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseInternalServerErr, "后端服务不可用"))
		return
	}
	defer func() { _ = backendConn.Close() }()

	// 双向转发
	done := make(chan struct{})

	// 启动心跳检测
	if p.heartbeat > 0 {
		pongWait := p.heartbeat * 2
		clientConn.SetPongHandler(func(string) error {
			return clientConn.SetReadDeadline(time.Now().Add(pongWait))
		})
		go func() {
			ticker := time.NewTicker(p.heartbeat)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					if err := clientConn.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second)); err != nil {
						return
					}
				case <-done:
					return
				}
			}
		}()
	}

	// 后端 → 客户端
	go func() {
		defer close(done)
		relay(backendConn, clientConn)
	}()

	// 客户端 → 后端
	relay(clientConn, backendConn)
	<-done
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
			_ = dst.WriteMessage(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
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
