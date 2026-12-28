package telemetry_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goairix/gateway/internal/config"
	"github.com/goairix/gateway/internal/metrics"
	"github.com/goairix/gateway/internal/telemetry"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/trace"
	logspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	tracespb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/protobuf/proto"
)

func TestRuntimeExportsGatewaySignals(t *testing.T) {
	var seen sync.Map
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var res *resourcepb.Resource
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		switch r.URL.Path {
		case "/v1/traces":
			var req tracespb.ExportTraceServiceRequest
			if err = proto.Unmarshal(body, &req); err != nil || len(req.ResourceSpans) != 1 {
				t.Errorf("trace payload: %v", err)
				return
			}
			rs := req.ResourceSpans[0]
			res = rs.GetResource()
			if len(rs.ScopeSpans) != 1 || len(rs.ScopeSpans[0].Spans) != 1 || rs.ScopeSpans[0].Spans[0].Name != "sampled" {
				t.Errorf("wrong exported spans: %v", rs.ScopeSpans)
			}
		case "/v1/metrics":
			var req metricspb.ExportMetricsServiceRequest
			if err = proto.Unmarshal(body, &req); err != nil || len(req.ResourceMetrics) != 1 {
				t.Errorf("metric payload: %v", err)
				return
			}
			res = req.ResourceMetrics[0].GetResource()
		case "/v1/logs":
			var req logspb.ExportLogsServiceRequest
			if err = proto.Unmarshal(body, &req); err != nil || len(req.ResourceLogs) != 1 {
				t.Errorf("log payload: %v", err)
				return
			}
			res = req.ResourceLogs[0].GetResource()
		default:
			t.Errorf("unexpected export path %q", r.URL.Path)
			return
		}
		var service string
		for _, attr := range res.GetAttributes() {
			if attr.Key == "service.name" {
				service = attr.Value.GetStringValue()
			}
		}
		if service != "edge" {
			t.Errorf("%s: service.name = %q", r.URL.Path, service)
		}
		seen.Store(r.URL.Path, true)
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer server.Close()
	exporter := config.ExporterConfig{Endpoint: strings.TrimPrefix(server.URL, "http://"), Protocol: "http"}
	rt, err := telemetry.New(t.Context(), &config.Config{
		Telemetry: config.TelemetryConfig{Enabled: true, ServiceName: "edge", Sampler: config.SamplerConfig{Type: "ratio", Ratio: 0.5}, Exporter: exporter},
		Metrics:   config.MetricsConfig{Enabled: true, Exporter: exporter},
		Log:       config.LogConfig{OTLPEnabled: true, Exporter: exporter},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	tracer := otel.Tracer("gateway")
	// TraceIDRatioBased compares the low 64 bits. Both parents deliberately have the opposite sampled flag.
	for _, tc := range []struct {
		name string
		id   trace.TraceID
		flag trace.TraceFlags
		want bool
	}{
		{"sampled", trace.TraceID{15: 1}, 0, true},
		{"dropped", trace.TraceID{8: 0xff}, trace.FlagsSampled, false},
	} {
		parent := trace.NewSpanContext(trace.SpanContextConfig{TraceID: tc.id, SpanID: trace.SpanID{7: 1}, TraceFlags: tc.flag})
		_, span := tracer.Start(trace.ContextWithRemoteSpanContext(ctx, parent), tc.name)
		if sc := span.SpanContext(); !sc.IsValid() || sc.TraceID() != tc.id || sc.IsSampled() != tc.want || span.IsRecording() != tc.want {
			t.Errorf("%s: invalid child sampling decision: %v", tc.name, sc)
		}
		span.End()
	}
	metrics.RecordRequest("/test", "GET", 200, time.Millisecond)
	var record log.Record
	record.SetBody(attribute.StringValue("test"))
	otel.GetLoggerProvider().Logger("gateway").Emit(ctx, record)
	if err := rt.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/v1/traces", "/v1/metrics", "/v1/logs"} {
		if _, ok := seen.Load(path); !ok {
			t.Errorf("missing %s export", path)
		}
	}
}

func TestRuntimeDisabledExportsKeepsLocalTracing(t *testing.T) {
	for _, tc := range []struct {
		sampler   string
		recording bool
	}{{"", true}, {"never", false}} {
		rt, err := telemetry.New(t.Context(), &config.Config{Telemetry: config.TelemetryConfig{Sampler: config.SamplerConfig{Type: tc.sampler}}})
		if err != nil {
			t.Fatal(err)
		}
		_, span := otel.Tracer("gateway").Start(t.Context(), "local")
		if !span.SpanContext().IsValid() || span.IsRecording() != tc.recording {
			t.Errorf("sampler %q: context=%v recording=%t", tc.sampler, span.SpanContext(), span.IsRecording())
		}
		span.End()
		if err := rt.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}
