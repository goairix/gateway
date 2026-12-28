package trace

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/goairix/gateway/internal/config"
	"go.opentelemetry.io/otel"
	oteltrace "go.opentelemetry.io/otel/trace"
	tracespb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"
)

func TestInitProvider_GRPC(t *testing.T) {
	cfg := config.TelemetryConfig{
		Enabled:     true,
		ServiceName: "test-gateway",
		Exporter: config.ExporterConfig{
			Type:     "otlp",
			Protocol: "grpc",
			Endpoint: "localhost:4317",
		},
		Sampler: config.SamplerConfig{
			Type: "never",
		},
	}

	shutdown, err := InitProvider(cfg)
	if err != nil {
		t.Fatalf("InitProvider() error: %v", err)
	}
	_, span := otel.Tracer("gateway").Start(t.Context(), "never")
	if !span.SpanContext().IsValid() || span.IsRecording() || span.SpanContext().IsSampled() {
		t.Error("never sampler must preserve an unsampled trace context")
	}
	span.End()
	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error: %v", err)
	}
}

func TestInitProvider_HTTP(t *testing.T) {
	cfg := config.TelemetryConfig{
		Enabled:     true,
		ServiceName: "test-gateway",
		Exporter: config.ExporterConfig{
			Type:     "otlp",
			Protocol: "http",
			Endpoint: "localhost:4318",
		},
		Sampler: config.SamplerConfig{
			Type: "never",
		},
	}

	shutdown, err := InitProvider(cfg)
	if err != nil {
		t.Fatalf("InitProvider() error: %v", err)
	}
	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error: %v", err)
	}
}

type collector struct {
	tracespb.UnimplementedTraceServiceServer
	requests chan *tracespb.ExportTraceServiceRequest
}

func (c *collector) Export(_ context.Context, req *tracespb.ExportTraceServiceRequest) (*tracespb.ExportTraceServiceResponse, error) {
	c.requests <- req
	return &tracespb.ExportTraceServiceResponse{}, nil
}

func TestRatioExportsToPlaintextGRPC(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	received := &collector{requests: make(chan *tracespb.ExportTraceServiceRequest, 1)}
	tracespb.RegisterTraceServiceServer(srv, received)
	go func() { _ = srv.Serve(listener) }()
	defer srv.Stop()
	shutdown, err := InitProvider(config.TelemetryConfig{
		Exporter: config.ExporterConfig{Endpoint: listener.Addr().String()},
		Sampler:  config.SamplerConfig{Type: "ratio", Ratio: 0.5},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	parent := oteltrace.NewSpanContext(oteltrace.SpanContextConfig{
		TraceID: oteltrace.TraceID{15: 1}, SpanID: oteltrace.SpanID{7: 1},
	})
	_, span := otel.Tracer("gateway").Start(oteltrace.ContextWithRemoteSpanContext(ctx, parent), "sampled-grpc")
	span.End()
	if err := shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case req := <-received.requests:
		if len(req.ResourceSpans) != 1 {
			t.Errorf("expected one batch of spans, got %v", req)
		}
	default:
		t.Error("no gRPC trace export")
	}
}
