package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	collector "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/protobuf/proto"

	"github.com/goairix/gateway/internal/config"
	"github.com/goairix/gateway/internal/discovery"
	"github.com/goairix/gateway/internal/metrics"
)

// TestGatewayMetricsExport 验证真实网关流量经 OTLP 导出，含流式期间的活跃数和结束后的状态码。
func TestGatewayMetricsExport(t *testing.T) {
	// InitMetrics 是进程级单例，隔离每次采集以支持重复运行。
	if os.Getenv("GATEWAY_METRICS_TEST_CHILD") != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestGatewayMetricsExport$")
		cmd.Env = append(os.Environ(), "GATEWAY_METRICS_TEST_CHILD=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	t.Setenv("OTEL_METRIC_EXPORT_INTERVAL", "20")
	packets := make(chan *collector.ExportMetricsServiceRequest, 100)
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		packet := &collector.ExportMetricsServiceRequest{}
		if err = proto.Unmarshal(data, packet); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case packets <- packet:
		default:
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	defer endpoint.Close()
	shutdown, err := metrics.InitMetrics(config.MetricsConfig{
		Enabled: true, Exporter: config.ExporterConfig{Protocol: "http", Endpoint: strings.TrimPrefix(endpoint.URL, "http://")},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if shutdownErr := shutdown(ctx); shutdownErr != nil {
			t.Error(shutdownErr)
		}
	}()

	finish := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(finish) }) }
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasPrefix(req.URL.Path, "/monitoring-ws/") {
			upgrader := websocket.Upgrader{}
			conn, upgradeErr := upgrader.Upgrade(w, req, nil)
			if upgradeErr != nil {
				t.Error(upgradeErr)
				return
			}
			_ = conn.Close()
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: hello\n\n")
		w.(http.Flusher).Flush()
		<-finish
	}))
	defer backend.Close()
	host, port := parseHostPort(t, backend.URL)
	cfg := &config.Config{
		Metrics: config.MetricsConfig{Enabled: true},
		Health:  config.HealthConfig{Path: "/health"},
		CORS:    config.CORSConfig{AllowedOrigins: []string{"*"}},
		Routes: []config.RouteConfig{
			{Name: "metric-stream", Prefix: "/observability-test/", Service: "backend", Type: "sse", LoadBalancer: "round_robin"},
			{Name: "metric-unavailable", Prefix: "/unavailable/", Service: "missing", Type: "http", LoadBalancer: "round_robin"},
			{Name: "metric-ws", Prefix: "/monitoring-ws/", Service: "backend", Type: "websocket", LoadBalancer: "round_robin"},
		},
	}
	disc := &mockDiscovery{instances: map[string][]discovery.ServiceInstance{
		"backend": {{ID: "backend", Host: host, Port: port, Weight: 1}},
	}}
	srv := New(cfg, disc)
	gateway := httptest.NewServer(srv.httpServer.Handler)
	defer gateway.Close()
	defer release()
	client := gateway.Client()
	client.Timeout = 3 * time.Second
	response, err := client.Get(gateway.URL + "/observability-test/user-123?token=private")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()

	waitForMetricPacket(t, packets, func(packet *collector.ExportMetricsServiceRequest) bool {
		return exportedSum(packet, "gateway_active_connections", map[string]string{"type": "sse"}) == 1
	})
	release()
	if _, err = io.Copy(io.Discard, response.Body); err != nil {
		t.Fatal(err)
	}
	if err = response.Body.Close(); err != nil {
		t.Fatal(err)
	}
	for path, status := range map[string]int{"/unavailable/test": 503, "/not-a-route": 404} {
		resp, requestErr := client.Get(gateway.URL + path)
		if requestErr != nil {
			t.Fatal(requestErr)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != status {
			t.Fatalf("%s 状态码错误: %d", path, resp.StatusCode)
		}
	}
	preflight, err := http.NewRequest("OPTIONS", gateway.URL+"/unavailable/check", nil)
	if err != nil {
		t.Fatal(err)
	}
	preflight.Header.Set("Origin", "https://example.com")
	preflight.Header.Set("Access-Control-Request-Method", "GET")
	preflightResponse, err := client.Do(preflight)
	if err != nil {
		t.Fatal(err)
	}
	preflightResponse.Body.Close()
	if preflightResponse.StatusCode != 204 {
		t.Fatal(preflightResponse.StatusCode)
	}
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gateway.URL, "http")+"/monitoring-ws/test", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = ws.SetReadDeadline(time.Now().Add(time.Second))
	_, _, _ = ws.ReadMessage()
	_ = ws.Close()
	packet := waitForMetricPacket(t, packets, func(packet *collector.ExportMetricsServiceRequest) bool {
		return exportedSum(packet, "gateway_request_total", map[string]string{"route": "/unavailable/", "status_code": "204", "method": "OPTIONS"}) == 1 && exportedSum(packet, "gateway_request_total", map[string]string{"route": "/observability-test/", "status_code": "200"}) == 1 &&
			exportedSum(packet, "gateway_request_total", map[string]string{"route": "/unavailable/", "status_code": "503"}) == 1 &&
			exportedSum(packet, "gateway_request_total", map[string]string{"route": "unmatched", "status_code": "404"}) == 1 &&
			exportedSum(packet, "gateway_request_total", map[string]string{"route": "/monitoring-ws/", "status_code": "101"}) == 1 &&
			exportedSum(packet, "gateway_active_connections", map[string]string{"type": "sse"}) == 0 &&
			exportedSum(packet, "gateway_active_connections", map[string]string{"type": "ws"}) == 0
	})

	var durationCount uint64
	for _, res := range packet.ResourceMetrics {
		for _, scope := range res.ScopeMetrics {
			for _, m := range scope.Metrics {
				if m.Name == "gateway_request_duration" {
					for _, point := range m.GetHistogram().GetDataPoints() {
						durationCount += point.Count
					}
				}
				if strings.Contains(m.String(), "user-123") || strings.Contains(m.String(), "token=private") {
					t.Error("指标标签包含原始用户路径或查询参数")
				}
			}
		}
	}
	if durationCount != 5 {
		t.Fatalf("5 次请求应各记录一次耗时，实际 %d", durationCount)
	}
}

func waitForMetricPacket(t *testing.T, packets <-chan *collector.ExportMetricsServiceRequest, match func(*collector.ExportMetricsServiceRequest) bool) *collector.ExportMetricsServiceRequest {
	t.Helper()
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	for {
		select {
		case packet := <-packets:
			if match(packet) {
				return packet
			}
		case <-timer.C:
			t.Fatal("等待 OTLP 指标超时")
			return nil
		}
	}
}

func exportedSum(packet *collector.ExportMetricsServiceRequest, name string, attrs map[string]string) int64 {
	var result int64
	for _, res := range packet.ResourceMetrics {
		for _, scope := range res.ScopeMetrics {
			for _, m := range scope.Metrics {
				if m.Name != name {
					continue
				}
				for _, point := range m.GetSum().GetDataPoints() {
					if numberPointMatches(point, attrs) {
						result += point.GetAsInt()
					}
				}
			}
		}
	}
	return result
}

func numberPointMatches(point *metricspb.NumberDataPoint, attrs map[string]string) bool {
	for key, value := range attrs {
		found := false
		for _, attr := range point.Attributes {
			if attr.Key == key && attr.Value.GetStringValue() == value {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
