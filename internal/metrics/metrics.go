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

	cbMu     sync.Mutex
	cbStates map[string]string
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
	circuit, circuitErr := meter.Int64UpDownCounter("gateway_circuit_breaker_state", metric.WithDescription("熔断器状态（按服务和状态区分，1=当前状态，0=非当前状态）"))
	if err := errors.Join(countErr, durationErr, activeErr, circuitErr); err != nil {
		return err
	}
	current.Store(&instruments{
		requestCounter:      count,
		requestDuration:     duration,
		activeConnections:   active,
		circuitBreakerState: circuit,
		cbStates:            make(map[string]string),
	})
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
func RecordRequest(route, method string, statusCode int, duration time.Duration) {
	RecordRequestContext(context.Background(), route, method, statusCode, duration)
}

// RecordRequestContext 携带请求上下文记录 HTTP 请求总数及时延（支持 OTel Exemplars）。
func RecordRequestContext(ctx context.Context, route, method string, statusCode int, duration time.Duration) {
	inst := current.Load()
	if inst == nil {
		return
	}
	attrs := attribute.NewSet(
		attribute.String("route", route),
		attribute.String("method", method),
		attribute.String("status_code", strconv.Itoa(statusCode)),
	)
	inst.requestCounter.Add(ctx, 1, metric.WithAttributeSet(attrs))
	inst.requestDuration.Record(ctx, duration.Seconds(), metric.WithAttributeSet(attrs))
}

var (
	connTypeOptHTTP = metric.WithAttributes(attribute.String("type", "http"))
	connTypeOptSSE  = metric.WithAttributes(attribute.String("type", "sse"))
	connTypeOptWS   = metric.WithAttributes(attribute.String("type", "ws"))
)

func connTypeOption(connType string) metric.AddOption {
	switch connType {
	case "http":
		return connTypeOptHTTP
	case "sse":
		return connTypeOptSSE
	case "ws":
		return connTypeOptWS
	default:
		return metric.WithAttributes(attribute.String("type", connType))
	}
}

// IncrActiveConn 增加指定类型的活跃连接数。
func IncrActiveConn(connType string) {
	IncrActiveConnContext(context.Background(), connType)
}

// IncrActiveConnContext 携带上下文增加活跃连接数。
func IncrActiveConnContext(ctx context.Context, connType string) {
	inst := current.Load()
	if inst == nil {
		return
	}
	inst.activeConnections.Add(ctx, 1, connTypeOption(connType))
}

// DecrActiveConn 减少指定类型的活跃连接数。
func DecrActiveConn(connType string) {
	DecrActiveConnContext(context.Background(), connType)
}

// DecrActiveConnContext 携带上下文减少活跃连接数。
func DecrActiveConnContext(ctx context.Context, connType string) {
	inst := current.Load()
	if inst == nil {
		return
	}
	inst.activeConnections.Add(ctx, -1, connTypeOption(connType))
}

// SetCircuitBreakerState 精确更新指定服务的熔断器当前状态（对旧状态减 1、新状态加 1，幂等无漂移）。
func SetCircuitBreakerState(service, state string) {
	inst := current.Load()
	if inst == nil {
		return
	}
	inst.cbMu.Lock()
	prev, existed := inst.cbStates[service]
	if existed && prev == state {
		inst.cbMu.Unlock()
		return
	}
	inst.cbStates[service] = state
	inst.cbMu.Unlock()

	ctx := context.Background()
	if existed {
		inst.circuitBreakerState.Add(ctx, -1, metric.WithAttributes(
			attribute.String("service", service),
			attribute.String("state", prev),
		))
	}
	inst.circuitBreakerState.Add(ctx, 1, metric.WithAttributes(
		attribute.String("service", service),
		attribute.String("state", state),
	))
}
