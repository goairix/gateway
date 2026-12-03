package logger

import (
	"bytes"
	"context"
	"log"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/goairix/gateway/config"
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
			t.Chdir(t.TempDir())
			var diagnostics bytes.Buffer
			oldWriter := log.Writer()
			log.SetOutput(&diagnostics)
			defer log.SetOutput(oldWriter)
			oldSlog, oldFlags, oldZap := slog.Default(), log.Flags(), current.Load()
			capture := &logCapture{}
			provider := sdklog.NewLoggerProvider(sdklog.WithProcessor(sdklog.NewSimpleProcessor(capture)))
			defer provider.Shutdown(t.Context())
			restore, err := Configure(config.LogConfig{Level: "warn", OTLPEnabled: enabled}, provider)
			if err != nil {
				t.Fatal(err)
			}
			sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{2}, TraceFlags: trace.FlagsSampled})
			ctx := trace.ContextWithSpanContext(t.Context(), sc)
			slog.Default().WithGroup("request").With("path", "/").InfoContext(ctx, "filtered")
			slog.WarnContext(ctx, "access")
			Info(ctx, "filtered")
			Warn(ctx, "discovery", AddField("service", "orders"))
			ZapLogger().Named("worker").Warn("raw")
			func() {
				defer func() {
					if recover() != "panic event" {
						t.Error("expected Zap panic")
					}
				}()
				Panic(ctx, "panic event")
			}()
			log.Print("sdk diagnostic")
			restore()
			if slog.Default() != oldSlog || log.Writer() != &diagnostics || log.Flags() != oldFlags || current.Load() != oldZap ||
				!strings.Contains(diagnostics.String(), "sdk diagnostic") {
				t.Fatal("global loggers or SDK diagnostic output changed")
			}
			data, err := os.ReadFile(config.LogPath + "/gateway.log")
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(data, []byte(`"trace_id":"`+sc.TraceID().String())) ||
				!bytes.Contains(data, []byte(`"msg":"discovery"`)) || !bytes.Contains(data, []byte(`"msg":"raw"`)) ||
				bytes.Contains(data, []byte(`"filtered"`)) || bytes.Contains(data, []byte(`"":`)) {
				t.Fatalf("unexpected local logs: %s", data)
			}
			if !enabled {
				if len(capture.records) != 0 {
					t.Fatalf("export disabled, got %d records", len(capture.records))
				}
				return
			}
			if len(capture.records) != 4 || capture.flushes != 1 {
				t.Fatalf("exported %d records, flushed %d times", len(capture.records), capture.flushes)
			}
			for i, msg := range []string{"access", "discovery", "raw", "panic event"} {
				r := capture.records[i]
				if r.Body().AsString() != msg {
					t.Fatalf("record %d body = %s", i, r.Body().AsString())
				}
				if i < 2 && (r.TraceID() != sc.TraceID() || r.SpanID() != sc.SpanID() || r.TraceFlags() != trace.FlagsSampled) {
					t.Fatalf("%s lost native span context", msg)
				}
			}
		})
	}
}
