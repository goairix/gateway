// Package telemetry assembles the gateway's enabled signals in a single runtime.
package telemetry

import (
	"cmp"
	"context"
	"errors"

	"github.com/goairix/gateway/internal/config"
	"github.com/goairix/gateway/internal/metrics"
	"github.com/goairix/gateway/internal/telemetry/otlp"
	"github.com/goairix/gateway/internal/trace"
	"github.com/goairix/observability"
	sharedlog "github.com/goairix/observability/log"
	"go.opentelemetry.io/otel"
)

// New starts the configured providers and installs them for gateway instrumentation.
func New(ctx context.Context, cfg *config.Config) (*observability.Runtime, error) {
	protocol, endpoint := otlp.Transport(cfg.Log.Exporter)
	service := observability.Service{Name: cmp.Or(cfg.Telemetry.ServiceName, "gateway")}
	rt, err := observability.New(ctx, service,
		trace.Signal(cfg.Telemetry),
		metrics.Signal(cfg.Metrics),
		sharedlog.New(sharedlog.Config{Enabled: cfg.Log.OTLPEnabled, Protocol: protocol, Endpoint: endpoint}),
	)
	if err != nil {
		return nil, err
	}
	if err := metrics.Register(rt.MeterProvider); err != nil {
		return nil, errors.Join(err, rt.Shutdown(ctx))
	}
	trace.Install(rt.TracerProvider)
	otel.SetMeterProvider(rt.MeterProvider)
	otel.SetLoggerProvider(rt.LoggerProvider)
	return rt, nil
}
