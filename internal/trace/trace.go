package trace

import (
	"cmp"
	"context"

	"github.com/goairix/gateway/internal/config"
	"github.com/goairix/gateway/internal/telemetry/otlp"
	"github.com/goairix/observability"
	sharedtrace "github.com/goairix/observability/trace"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	oteltrace "go.opentelemetry.io/otel/trace"
)

// Signal translates the gateway defaults into the shared trace configuration.
func Signal(cfg config.TelemetryConfig) observability.Signal {
	protocol, endpoint := otlp.Transport(cfg.Exporter)
	sampler := sharedtrace.SamplerConfig{Type: cfg.Sampler.Type, Ratio: cfg.Sampler.Ratio}
	if cfg.Enabled && sampler.Type == "" {
		// Existing gateways with export enabled default to the configured ratio (zero if omitted).
		sampler.Type = "ratio"
	}
	return sharedtrace.New(sharedtrace.Config{Enabled: cfg.Enabled, Endpoint: endpoint, Protocol: protocol, Sampler: sampler})
}

// Install supplies the provider and W3C propagation to gateway instrumentation.
func Install(p oteltrace.TracerProvider) {
	otel.SetTracerProvider(p)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))
}

// InitProvider starts tracing independently for existing callers.
func InitProvider(cfg config.TelemetryConfig) (func(context.Context) error, error) {
	cfg.Enabled = true
	rt, err := observability.New(context.Background(), observability.Service{Name: cmp.Or(cfg.ServiceName, "gateway")}, Signal(cfg))
	if err != nil {
		return nil, err
	}
	Install(rt.TracerProvider)
	return rt.Shutdown, nil
}
