package logger

import (
	"bytes"
	"context"
	"log"
	"log/slog"
	"strings"
	"testing"

	"github.com/goairix/gateway/internal/config"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/trace"
)

type logCapture struct {
	records []sdklog.Record
	flushes int
}

func (c *logCapture) Export(_ context.Context, records []sdklog.Record) error {
	for _, r := range records {
		c.records = append(c.records, r.Clone())
	}
	return nil
}

func (c *logCapture) ForceFlush(context.Context) error { c.flushes++; return nil }
func (*logCapture) Shutdown(context.Context) error     { return nil }

func TestConfigureLogOutputs(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		name := "local"
		if enabled {
			name = "otlp"
		}
		t.Run(name, func(t *testing.T) {
			var diagnostics bytes.Buffer
			var localOut bytes.Buffer
			oldWriter := log.Writer()
			log.SetOutput(&diagnostics)
			defer log.SetOutput(oldWriter)
			oldSlog, oldFlags := slog.Default(), log.Flags()

			capture := &logCapture{}
			provider := sdklog.NewLoggerProvider(sdklog.WithProcessor(sdklog.NewSimpleProcessor(capture)))
			defer provider.Shutdown(t.Context())

			restore, err := configureWithWriter(config.LogConfig{Level: "warn", OTLPEnabled: enabled}, provider, &localOut)
			if err != nil {
				t.Fatal(err)
			}

			sc := trace.NewSpanContext(trace.SpanContextConfig{
				TraceID:    trace.TraceID{1},
				SpanID:     trace.SpanID{2},
				TraceFlags: trace.FlagsSampled,
			})
			ctx := trace.ContextWithSpanContext(t.Context(), sc)

			slog.Default().WithGroup("request").With("path", "/").InfoContext(ctx, "filtered")
			slog.WarnContext(ctx, "access", "service", "orders")
			slog.ErrorContext(ctx, "upstream failed")
			log.Print("sdk diagnostic")
			restore()

			if slog.Default() != oldSlog || log.Writer() != &diagnostics || log.Flags() != oldFlags ||
				!strings.Contains(diagnostics.String(), "sdk diagnostic") {
				t.Fatal("global loggers or SDK diagnostic output changed")
			}

			out := localOut.String()
			if !strings.Contains(out, `"trace_id":"`+sc.TraceID().String()+`"`) ||
				!strings.Contains(out, `"msg":"access"`) ||
				!strings.Contains(out, `"msg":"upstream failed"`) ||
				strings.Contains(out, `"filtered"`) {
				t.Fatalf("unexpected local logs: %s", out)
			}

			if !enabled {
				if len(capture.records) != 0 {
					t.Fatalf("export disabled, got %d records", len(capture.records))
				}
				return
			}
			if len(capture.records) != 2 {
				t.Fatalf("exported %d records, want 2", len(capture.records))
			}
			for i, msg := range []string{"access", "upstream failed"} {
				r := capture.records[i]
				if r.Body().AsString() != msg {
					t.Fatalf("record %d body = %s, want %s", i, r.Body().AsString(), msg)
				}
				if r.TraceID() != sc.TraceID() || r.SpanID() != sc.SpanID() || r.TraceFlags() != trace.FlagsSampled {
					t.Fatalf("%s lost native span context", msg)
				}
			}
		})
	}
}

func TestConfigureValidation(t *testing.T) {
	if _, err := Configure(config.LogConfig{Level: "invalid"}, nil); err == nil {
		t.Fatal("expected error for invalid log level")
	}
	if _, err := Configure(config.LogConfig{Level: "info", OTLPEnabled: true}, nil); err == nil {
		t.Fatal("expected error when OTLP enabled without provider")
	}
}
