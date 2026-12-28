package proxy

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goairix/gateway/internal/discovery"
)

// TestSSEProxy_ReusesBackendConnections 防止已完成的请求各自留下无法复用的后端连接。
func TestSSEProxy_ReusesBackendConnections(t *testing.T) {
	for _, tt := range []struct {
		name         string
		contentType  string
		body         string
		rebuildProxy bool
	}{
		{name: "sse", contentType: "text/event-stream", body: "data: hello\n\n"},
		{name: "sse_after_reload", contentType: "text/event-stream", body: "data: hello\n\n", rebuildProxy: true},
		{name: "json", contentType: "application/json", body: `{"status":"ok"}`},
		{name: "json_after_reload", contentType: "application/json", body: `{"status":"ok"}`, rebuildProxy: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var connections atomic.Int64
			backend := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tt.contentType)
				_, _ = fmt.Fprint(w, tt.body)
				w.(http.Flusher).Flush()
			}))
			backend.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				if state == http.StateNew {
					connections.Add(1)
				}
			}
			backend.Start()
			defer backend.Close()

			host, port := parseHostPort(t, backend.URL)
			instance := &discovery.ServiceInstance{Host: host, Port: port}
			proxy := NewSSEProxy()
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				p := proxy
				if tt.rebuildProxy {
					// 配置热更新会重建 Dispatcher 和 SSEProxy，连接池仍须复用。
					p = NewSSEProxy()
				}
				p.Forward(w, r, instance, false, "")
			}))
			defer gateway.Close()
			client := gateway.Client()
			client.Timeout = 5 * time.Second

			const requests = 100
			for range requests {
				resp, err := client.Get(gateway.URL + "/events")
				if err != nil {
					t.Fatalf("请求网关失败: %v", err)
				}
				body, readErr := io.ReadAll(resp.Body)
				closeErr := resp.Body.Close()
				if readErr != nil || closeErr != nil {
					t.Fatalf("读取或关闭响应失败: read=%v close=%v", readErr, closeErr)
				}
				if resp.StatusCode != http.StatusOK || string(body) != tt.body {
					t.Fatalf("响应不符合预期: status=%d body=%q", resp.StatusCode, body)
				}
			}

			if got := connections.Load(); got != 1 {
				t.Fatalf("%d 个顺序完成的请求应复用 1 条后端连接，实际建立 %d 条", requests, got)
			}
		})
	}
}
