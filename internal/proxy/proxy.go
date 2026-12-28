package proxy

import (
	"context"
	"net/http"
	"strings"

	"github.com/goairix/gateway/internal/discovery"
	"github.com/goairix/gateway/internal/config"
)

// Dispatcher 代理调度器，根据协议类型分发请求到对应的代理
type Dispatcher struct {
	httpProxy *HTTPProxy
	wsProxy   *WebSocketProxy
	sseProxy  *SSEProxy
}

// NewDispatcher 创建代理调度器
func NewDispatcher() *Dispatcher {
	return &Dispatcher{
		httpProxy: NewHTTPProxy(),
		wsProxy:   NewWebSocketProxy(),
		sseProxy:  NewSSEProxy(),
	}
}

// SetAllowedOrigins 配置 WebSocket 代理允许的 Origin 列表。
func (d *Dispatcher) SetAllowedOrigins(origins []string) {
	d.wsProxy.SetAllowedOrigins(origins)
}

type resolvedServiceKey struct{}

// WithResolvedService 将路由/灰度解析后的最终目标服务名绑定到请求上下文，供熔断器按准确服务名统计（含 K8s FQN）。
func WithResolvedService(ctx context.Context, serviceName string) context.Context {
	return context.WithValue(ctx, resolvedServiceKey{}, serviceName)
}

// ResetTLSTransports 在配置热更新时重置上游 TLS 连接池与配置缓存，释放旧连接并重新加载轮换后的证书。
func (d *Dispatcher) ResetTLSTransports() {
	if d == nil {
		return
	}
	d.httpProxy.ResetTLSTransports()
	d.sseProxy.ResetTLSTransports()
	d.wsProxy.ResetTLSTransports()
}

// SetStreamContext 绑定长连接 SSE 的独立停机取消上下文（与普通 HTTP 请求排空解耦）。
func (d *Dispatcher) SetStreamContext(ctx context.Context) {
	if d != nil && d.sseProxy != nil {
		d.sseProxy.SetStreamContext(ctx)
	}
}

// TransportFor 返回匹配指定上游 TLS 配置的复用 HTTP 传输层（供流量镜像等旁路使用）。
func (d *Dispatcher) TransportFor(tlsCfg *discovery.TLSConfig) (*http.Transport, error) {
	if d == nil || d.httpProxy == nil {
		return defaultHTTPTransport, nil
	}
	tr, _, err := d.httpProxy.transportFor(tlsCfg)
	return tr, err
}

// Shutdown 优雅关闭活跃的长连接代理隧道（如 WebSocket）并释放 TLS 空闲连接。
func (d *Dispatcher) Shutdown(ctx context.Context) error {
	d.ResetTLSTransports()
	return d.wsProxy.Shutdown(ctx)
}

// CircuitBreakerSnapshots 返回当前节点所有实例级熔断器的实时状态。
func (d *Dispatcher) CircuitBreakerSnapshots() []BreakerSnapshot {
	if d == nil || d.httpProxy == nil {
		return nil
	}
	return d.httpProxy.CircuitBreakerSnapshots()
}

// Forward 根据请求类型分发到对应的代理处理（单实例模式）。
func (d *Dispatcher) Forward(w http.ResponseWriter, r *http.Request, route *config.RouteConfig, instance *discovery.ServiceInstance) {
	d.ForwardWithSelector(w, r, route, instance, nil)
}

// ForwardWithSelector 分发请求，并在 HTTP 重试或熔断触发时支持通过 selectNext 切换备用后端实例。
func (d *Dispatcher) ForwardWithSelector(
	w http.ResponseWriter,
	r *http.Request,
	route *config.RouteConfig,
	instance *discovery.ServiceInstance,
	selectNext InstanceSelector,
) {
	switch RequestProtocol(r, route.Type) {
	case "ws":
		d.wsProxy.forward(w, r, instance, route.StripPrefix, route.Prefix, route.WebSocket, route.UpstreamTLS)
	case "sse":
		d.sseProxy.forward(w, r, instance, route.StripPrefix, route.Prefix, route.SSE, route.UpstreamTLS)
	default:
		if route.Timeout > 0 {
			ctx, cancel := context.WithTimeout(r.Context(), route.Timeout)
			defer cancel()
			r = r.WithContext(ctx)
		}
		d.httpProxy.forward(w, r, route, instance, route.StripPrefix, route.Prefix, selectNext)
	}
}

// RequestProtocol 返回实际转发协议，供调度器和监控统一使用。
// 仅当路由显式配置为 type: websocket 时才允许 WebSocket 升级，防止普通 HTTP/SSE 路由被协议混淆绕过超时限制。
func RequestProtocol(r *http.Request, routeType string) string {
	if routeType == "websocket" && isWebSocketRequest(r) {
		return "ws"
	}
	if routeType == "sse" {
		return "sse"
	}
	return "http"
}

// isWebSocketRequest 检查是否为 WebSocket 升级请求。
// 遍历所有 Connection 头字段，处理多头或多逗号分隔值。
func isWebSocketRequest(r *http.Request) bool {
	if !strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") {
		return false
	}
	for _, header := range r.Header.Values("Connection") {
		for _, v := range strings.Split(header, ",") {
			if strings.EqualFold(strings.TrimSpace(v), "upgrade") {
				return true
			}
		}
	}
	return false
}
