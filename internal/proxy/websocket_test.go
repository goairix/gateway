package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goairix/gateway/internal/config"
	"github.com/goairix/gateway/internal/discovery"
	"github.com/gorilla/websocket"
)

// TestWebSocketProxy_BiDirectional 测试 WebSocket 双向透传功能
func TestWebSocketProxy_BiDirectional(t *testing.T) {
	// 创建模拟后端 WebSocket echo 服务器
	backendUpgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool { return true },
	}

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := backendUpgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Logf("后端升级 WebSocket 失败: %v", err)
			return
		}
		defer conn.Close()

		// echo 服务：收到消息原样返回
		for {
			msgType, msg, err := conn.ReadMessage()
			if err != nil {
				break
			}
			if err := conn.WriteMessage(msgType, msg); err != nil {
				break
			}
		}
	}))
	defer backend.Close()

	// 解析后端地址
	host, port := parseHostPort(t, backend.URL)

	instance := &discovery.ServiceInstance{
		Host: host,
		Port: port,
	}

	// 创建网关 WebSocket 代理服务器
	wsProxy := NewWebSocketProxy()
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wsProxy.Forward(w, r, instance)
	}))
	defer gateway.Close()

	// 将 http:// 替换为 ws:// 以建立 WebSocket 连接
	gatewayWsURL := "ws" + strings.TrimPrefix(gateway.URL, "http") + "/echo"

	// 客户端连接到网关
	clientConn, _, err := websocket.DefaultDialer.Dial(gatewayWsURL, nil)
	if err != nil {
		t.Fatalf("客户端连接网关失败: %v", err)
	}
	defer clientConn.Close()

	// 发送测试消息
	testMsg := "hello websocket"
	if err := clientConn.WriteMessage(websocket.TextMessage, []byte(testMsg)); err != nil {
		t.Fatalf("发送消息失败: %v", err)
	}

	// 设置读取超时并验证 echo 返回
	clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	msgType, received, err := clientConn.ReadMessage()
	if err != nil {
		t.Fatalf("读取消息失败: %v", err)
	}
	if msgType != websocket.TextMessage {
		t.Errorf("期望消息类型 %d，实际得到 %d", websocket.TextMessage, msgType)
	}
	if string(received) != testMsg {
		t.Errorf("期望收到 %q，实际得到 %q", testMsg, string(received))
	}
}

// newEchoBackend 创建 WebSocket echo 后端服务器
func newEchoBackend(t *testing.T) (*httptest.Server, *discovery.ServiceInstance) {
	t.Helper()
	backendUpgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool { return true },
	}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := backendUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			msgType, msg, err := conn.ReadMessage()
			if err != nil {
				break
			}
			conn.WriteMessage(msgType, msg)
		}
	}))
	host, port := parseHostPort(t, backend.URL)
	return backend, &discovery.ServiceInstance{Host: host, Port: port}
}

// TestWebSocketProxy_Heartbeat 验证心跳 ping 帧按配置间隔发送
func TestWebSocketProxy_Heartbeat(t *testing.T) {
	backend, instance := newEchoBackend(t)
	defer backend.Close()

	wsProxy := NewWebSocketProxy()
	wsProxy.Configure(&config.WebSocketConfig{
		Heartbeat: 100 * time.Millisecond,
	})

	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wsProxy.Forward(w, r, instance)
	}))
	defer gateway.Close()

	gatewayWsURL := "ws" + strings.TrimPrefix(gateway.URL, "http") + "/ws"

	clientConn, _, err := websocket.DefaultDialer.Dial(gatewayWsURL, nil)
	if err != nil {
		t.Fatalf("连接失败: %v", err)
	}
	defer clientConn.Close()

	// 记录收到的 ping 帧
	pingCount := 0
	var mu sync.Mutex
	clientConn.SetPingHandler(func(appData string) error {
		mu.Lock()
		pingCount++
		mu.Unlock()
		// 回复 pong
		return clientConn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(time.Second))
	})

	// 在后台读取消息以触发 ping handler
	go func() {
		for {
			_, _, err := clientConn.ReadMessage()
			if err != nil {
				return
			}
		}
	}()

	// 等待足够时间收到至少 2 个 ping
	time.Sleep(350 * time.Millisecond)

	mu.Lock()
	count := pingCount
	mu.Unlock()

	if count < 2 {
		t.Errorf("期望至少收到 2 个 ping，实际收到 %d", count)
	}
}

// TestWebSocketProxy_MaxConnections 验证超过最大连接数时返回 503
func TestWebSocketProxy_MaxConnections(t *testing.T) {
	backend, instance := newEchoBackend(t)
	defer backend.Close()

	wsProxy := NewWebSocketProxy()
	wsProxy.Configure(&config.WebSocketConfig{
		MaxConnections: 1,
	})

	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wsProxy.Forward(w, r, instance)
	}))
	defer gateway.Close()

	gatewayWsURL := "ws" + strings.TrimPrefix(gateway.URL, "http") + "/ws"

	// 第一个连接应成功
	conn1, _, err := websocket.DefaultDialer.Dial(gatewayWsURL, nil)
	if err != nil {
		t.Fatalf("第一个连接失败: %v", err)
	}
	defer conn1.Close()

	// 第二个连接应被拒绝（503）
	_, resp, err := websocket.DefaultDialer.Dial(gatewayWsURL, nil)
	if err == nil {
		t.Fatal("期望第二个连接被拒绝，但成功了")
	}
	if resp != nil && resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("期望状态码 503，实际 %d", resp.StatusCode)
	}
}

// TestWebSocketProxy_ForwardsQueryAndHeaders 验证代理向后端发起握手时，
// 透传了原始请求的查询串和请求头（鉴权头等），否则后端会拒绝握手返回 bad handshake
func TestWebSocketProxy_ForwardsQueryAndHeaders(t *testing.T) {
	backendUpgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool { return true },
	}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 后端要求带 token 查询参数和 Authorization 头，否则拒绝握手
		if r.URL.Path != "/ws" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("token") != "abc123" {
			http.Error(w, "缺少 token", http.StatusBadRequest)
			return
		}
		if r.Header.Get("Authorization") != "Bearer xyz" {
			http.Error(w, "缺少鉴权", http.StatusUnauthorized)
			return
		}
		conn, err := backendUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			msgType, msg, err := conn.ReadMessage()
			if err != nil {
				break
			}
			_ = conn.WriteMessage(msgType, msg)
		}
	}))
	defer backend.Close()

	host, port := parseHostPort(t, backend.URL)
	instance := &discovery.ServiceInstance{Host: host, Port: port}

	d := NewDispatcher()
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.Forward(w, r, &config.RouteConfig{Prefix: "/gateway", StripPrefix: true}, instance)
	}))
	defer gateway.Close()

	gatewayWsURL := "ws" + strings.TrimPrefix(gateway.URL, "http") + "/gateway/ws?token=abc123"

	header := http.Header{}
	header.Set("Authorization", "Bearer xyz")
	clientConn, _, err := websocket.DefaultDialer.Dial(gatewayWsURL, header)
	if err != nil {
		t.Fatalf("客户端连接网关失败（query/header 未透传）: %v", err)
	}
	defer func() { _ = clientConn.Close() }()

	testMsg := "ping"
	if err := clientConn.WriteMessage(websocket.TextMessage, []byte(testMsg)); err != nil {
		t.Fatalf("发送消息失败: %v", err)
	}
	_ = clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, received, err := clientConn.ReadMessage()
	if err != nil {
		t.Fatalf("读取消息失败: %v", err)
	}
	if string(received) != testMsg {
		t.Errorf("期望收到 %q，实际 %q", testMsg, string(received))
	}
}

func TestFilterWebSocketHeaders(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/ws", nil)
	req.RemoteAddr = "203.0.113.10:5555"
	req.Header.Add("Connection", "Upgrade, X-Local")
	req.Header.Add("X-Local", "hop")
	req.Header.Add("Authorization", "Bearer test")
	req.Header.Add("X-Forwarded-For", "127.0.0.1")
	dst := filterWebSocketHeaders(req)
	if dst.Get("X-Local") != "" || dst.Get("Connection") != "" || dst.Get("Authorization") != "Bearer test" || req.Header.Get("X-Local") != "hop" {
		t.Fatal("后端握手必须过滤逐跳请求头并保留原请求")
	}
	if dst.Get("X-Forwarded-For") != "203.0.113.10" {
		t.Fatalf("spoofed XFF survived WS filter: got %q", dst.Get("X-Forwarded-For"))
	}
}

func TestDispatcherWebSocketDisconnect(t *testing.T) {
	for _, disconnect := range []string{"client", "backend"} {
		t.Run(disconnect, func(t *testing.T) {
			accepted := make(chan *websocket.Conn, 1)
			testUpgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := testUpgrader.Upgrade(w, r, nil)
				if err == nil {
					accepted <- conn
				}
			}))
			defer backend.Close()
			host, port := parseHostPort(t, backend.URL)
			instance := &discovery.ServiceInstance{Host: host, Port: port}
			d := NewDispatcher()
			done := make(chan struct{})
			route := &config.RouteConfig{Type: "websocket", Prefix: "/ws", Timeout: time.Nanosecond, WebSocket: &config.WebSocketConfig{MaxConnections: 1}}
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				d.Forward(w, r, route, instance)
				close(done)
			}))
			defer gateway.Close()
			client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gateway.URL, "http")+"/ws", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			var upstream *websocket.Conn
			select {
			case upstream = <-accepted:
			case <-time.After(2 * time.Second):
				t.Fatal("backend handshake timed out")
			}
			defer upstream.Close()
			if disconnect == "client" {
				client.Close()
			} else {
				upstream.Close()
			}
			// 另一端不读取关闭帧，也不回应关闭握手。
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("idle peer kept the proxy handler alive")
			}
			if len(d.wsProxy.active) != 0 {
				t.Fatal("connection slot still reserved")
			}
		})
	}
}

func TestWebSocketRouteCapacity(t *testing.T) {
	p := NewWebSocketProxy()
	// 热更新前接入的无限额连接计入新限额。
	if _, ok := p.acquire("/a", nil); !ok {
		t.Fatal("unlimited slot rejected")
	}
	cfg := &config.WebSocketConfig{MaxConnections: 3, Heartbeat: time.Second}
	var granted atomic.Int32
	var workers sync.WaitGroup
	for range 30 {
		workers.Go(func() {
			if interval, ok := p.acquire("/a", cfg); ok {
				if interval != cfg.Heartbeat {
					t.Errorf("heartbeat = %s", interval)
				}
				granted.Add(1)
			}
		})
	}
	workers.Wait()
	if granted.Load() != 2 {
		t.Fatalf("granted %d extra slots", granted.Load())
	}
	if _, ok := p.acquire("/b", cfg); !ok {
		t.Fatal("one route consumed another route's limit")
	}
}

func TestDispatcherWebSocketHeartbeatClosesSilentClient(t *testing.T) {
	backend, instance := newEchoBackend(t)
	defer backend.Close()
	d := NewDispatcher()
	done := make(chan struct{})
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.Forward(w, r, &config.RouteConfig{Type: "websocket", Prefix: "/ws", WebSocket: &config.WebSocketConfig{Heartbeat: 30 * time.Millisecond}}, instance)
		close(done)
	}))
	defer gateway.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gateway.URL, "http")+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("missing first pong kept connection alive")
	}
}
