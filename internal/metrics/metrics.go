// Package metrics 提供网关请求、连接和熔断器指标。
package metrics

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goairix/gateway/internal/config"
	"github.com/goairix/gateway/internal/telemetry/otlp"
	"github.com/goairix/observability"
	sharedmetrics "github.com/goairix/observability/metrics"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

type instruments struct {
	requestCounter      metric.Int64Counter
	requestDuration     metric.Float64Histogram
	activeConnections   metric.Int64UpDownCounter
	circuitBreakerState metric.Int64UpDownCounter
}

var current atomic.Pointer[instruments]

// Signal uses the shared periodic OTLP metrics exporter.
func Signal(cfg config.MetricsConfig) observability.Signal {
	protocol, endpoint := otlp.Transport(cfg.Exporter)
	return sharedmetrics.New(sharedmetrics.Config{Enabled: cfg.Enabled, Protocol: protocol, Endpoint: endpoint})
}

// Register binds the existing gateway instruments to a runtime's provider.
func Register(p metric.MeterProvider) error {
	meter := p.Meter("github.com/goairix/gateway")
	count, countErr := meter.Int64Counter("gateway_request_total", metric.WithDescription("网关处理的请求总数"))
	duration, durationErr := meter.Float64Histogram("gateway_request_duration", metric.WithDescription("网关请求处理时延（秒）"), metric.WithUnit("s"))
	active, activeErr := meter.Int64UpDownCounter("gateway_active_connections", metric.WithDescription("当前活跃连接数（按连接类型区分）"))
	circuit, circuitErr := meter.Int64UpDownCounter("gateway_circuit_breaker_state", metric.WithDescription("熔断器状态（按服务和状态区分）"))
	if err := errors.Join(countErr, durationErr, activeErr, circuitErr); err != nil {
		return err
	}
	current.Store(&instruments{requestCounter: count, requestDuration: duration, activeConnections: active, circuitBreakerState: circuit})
	return nil
}

var standalone struct {
	sync.Once
	runtime *observability.Runtime
	err     error
}

// InitMetrics starts the process-wide metrics runtime for standalone callers.
func InitMetrics(cfg config.MetricsConfig) (func(context.Context) error, error) {
	standalone.Do(func() {
		ctx := context.Background()
		cfg.Enabled = true
		rt, err := observability.New(ctx, observability.Service{Name: "gateway"}, Signal(cfg))
		if err == nil {
			if err = Register(rt.MeterProvider); err != nil {
				err = errors.Join(err, rt.Shutdown(ctx))
			}
		}
		standalone.runtime, standalone.err = rt, err
	})
	if standalone.err != nil {
		return nil, standalone.err
	}
	return standalone.runtime.Shutdown, nil
}

// RecordRequest 记录一次 HTTP 请求的总数及时延。
// route：路由路径，method：HTTP 方法，statusCode：响应状态码，duration：请求耗时。
func RecordRequest(route, method string, statusCode int, duration time.Duration) {
	instruments := current.Load()
	if instruments == nil {
		return
	}

	ctx := context.Background()

	// 公共属性集合
	attrs := attribute.NewSet(
		attribute.String("route", route),
		attribute.String("method", method),
		attribute.String("status_code", strconv.Itoa(statusCode)),
	)

	// 增加请求计数
	instruments.requestCounter.Add(ctx, 1, metric.WithAttributeSet(attrs))

	// 记录时延（转换为秒）
	instruments.requestDuration.Record(ctx, duration.Seconds(), metric.WithAttributeSet(attrs))
}

// IncrActiveConn 增加指定类型的活跃连接数。
// connType 取值：ws（WebSocket）、sse（Server-Sent Events）、http（普通 HTTP）。
func IncrActiveConn(connType string) {
	instruments := current.Load()
	if instruments == nil {
		return
	}
	instruments.activeConnections.Add(
		context.Background(),
		1,
		metric.WithAttributes(attribute.String("type", connType)),
	)
}

// DecrActiveConn 减少指定类型的活跃连接数。
// connType 取值：ws（WebSocket）、sse（Server-Sent Events）、http（普通 HTTP）。
func DecrActiveConn(connType string) {
	instruments := current.Load()
	if instruments == nil {
		return
	}
	instruments.activeConnections.Add(
		context.Background(),
		-1,
		metric.WithAttributes(attribute.String("type", connType)),
	)
}

// SetCircuitBreakerState 更新熔断器状态指标。
// service：服务名称，state：状态值（closed/open/half_open）。
// 每次调用将对应 (service, state) 组合的计数器加 1，
// 适用于记录状态变更事件；若需精确跟踪当前状态，
// 调用方应在切换前对旧状态执行相反操作（Add -1）。
func SetCircuitBreakerState(service, state string) {
	instruments := current.Load()
	if instruments == nil {
		return
	}
	instruments.circuitBreakerState.Add(
		context.Background(),
		1,
		metric.WithAttributes(
			attribute.String("service", service),
			attribute.String("state", state),
		),
	)
}
