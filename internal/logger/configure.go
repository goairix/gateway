package logger

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"strings"

	"github.com/goairix/gateway/internal/config"
	"go.opentelemetry.io/contrib/bridges/otelslog"
	otellog "go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/trace"
)

const scope = "github.com/goairix/gateway"

// Configure installs the gateway slog logger until restore is called at shutdown.
func Configure(cfg config.LogConfig, provider otellog.LoggerProvider) (restore func(), err error) {
	return configureWithWriter(cfg, provider, os.Stderr)
}

func configureWithWriter(cfg config.LogConfig, provider otellog.LoggerProvider, out io.Writer) (restore func(), err error) {
	minLevel, err := parseLevel(cfg.Level)
	if err != nil {
		return nil, err
	}
	if cfg.Debug && minLevel > slog.LevelDebug {
		minLevel = slog.LevelDebug
	}
	if !cfg.OTLPEnabled {
		provider = nil
	} else if provider == nil {
		return nil, errors.New("启用 OTLP 日志需要 LoggerProvider")
	}

	opts := &slog.HandlerOptions{Level: minLevel}
	var local slog.Handler
	if cfg.Debug {
		local = slog.NewTextHandler(out, opts)
	} else {
		local = slog.NewJSONHandler(out, opts)
	}
	local = traceHandler{Handler: local}

	handler := local
	if provider != nil {
		remote := otelslog.NewHandler(scope, otelslog.WithLoggerProvider(provider))
		handler = levelHandler{Handler: slog.NewMultiHandler(local, remote), min: minLevel}
	}

	previous := slog.Default()
	oldLevel := slog.SetLogLoggerLevel(minLevel)
	writer, flags := log.Writer(), log.Flags()

	// Keep stdlib log diagnostics on the original writer to avoid feedback loops
	// when OTLP exporters emit error messages.
	setDefault := func(l *slog.Logger) {
		slog.SetDefault(l)
		log.SetOutput(writer)
		log.SetFlags(flags)
	}
	setDefault(slog.New(handler))

	return func() {
		setDefault(previous)
		slog.SetLogLoggerLevel(oldLevel)
	}, nil
}

func parseLevel(raw string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "info":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, fmt.Errorf("无效的日志级别 %q", raw)
	}
}

// traceHandler attaches trace_id and span_id attributes to local slog records
// when the context carries an active OpenTelemetry SpanContext.
type traceHandler struct {
	slog.Handler
}

func (h traceHandler) Handle(ctx context.Context, r slog.Record) error {
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		r = r.Clone()
		r.AddAttrs(
			slog.String("trace_id", sc.TraceID().String()),
			slog.String("span_id", sc.SpanID().String()),
		)
	}
	return h.Handler.Handle(ctx, r)
}

func (h traceHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return traceHandler{Handler: h.Handler.WithAttrs(attrs)}
}

func (h traceHandler) WithGroup(name string) slog.Handler {
	return traceHandler{Handler: h.Handler.WithGroup(name)}
}

// levelHandler applies the same minimum level to the OTel and local outputs.
type levelHandler struct {
	slog.Handler
	min slog.Level
}

func (h levelHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return level >= h.min && h.Handler.Enabled(ctx, level)
}

func (h levelHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return levelHandler{Handler: h.Handler.WithAttrs(attrs), min: h.min}
}

func (h levelHandler) WithGroup(name string) slog.Handler {
	return levelHandler{Handler: h.Handler.WithGroup(name), min: h.min}
}
