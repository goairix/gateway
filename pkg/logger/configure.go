package logger

import (
	"context"
	"errors"
	"log"
	"log/slog"
	"os"

	"github.com/goairix/gateway/config"
	"go.opentelemetry.io/contrib/bridges/otelslog"
	otellog "go.opentelemetry.io/otel/log"
	"go.uber.org/zap/zapcore"
)

const scope = "github.com/goairix/gateway"

// Configure installs the gateway loggers until restore is called at shutdown.
func Configure(cfg config.LogConfig, provider otellog.LoggerProvider) (restore func(), err error) {
	var level zapcore.Level
	if err := level.Set(cfg.Level); err != nil {
		return nil, err
	}
	if cfg.Debug && level == zapcore.InfoLevel {
		level = zapcore.DebugLevel
	}
	if !cfg.OTLPEnabled {
		provider = nil
	} else if provider == nil {
		return nil, errors.New("启用 OTLP 日志需要 LoggerProvider")
	}
	next, file, err := newZapLogger(cfg.Debug, level, provider)
	if err != nil {
		return nil, err
	}
	prev := current.Swap(next)
	minLevel := slog.Level(level) * 4
	oldLevel := slog.SetLogLoggerLevel(minLevel)
	reset := func() {
		slog.SetLogLoggerLevel(oldLevel)
		current.Store(prev)
		_ = file.Close()
	}
	if provider == nil {
		return reset, nil
	}

	local := slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: minLevel})
	remote := otelslog.NewHandler(scope, otelslog.WithLoggerProvider(provider))
	previous := slog.Default()
	writer, flags := log.Writer(), log.Flags()
	// Keep SDK diagnostics on the standard logger to avoid exporting exporter failures.
	setDefault := func(l *slog.Logger) {
		slog.SetDefault(l)
		log.SetOutput(writer)
		log.SetFlags(flags)
	}
	setDefault(slog.New(levelHandler{slog.NewMultiHandler(local, remote), minLevel}))
	return func() {
		setDefault(previous)
		reset()
	}, nil
}

// levelHandler applies the same minimum to the OTel and local outputs.
type levelHandler struct {
	slog.Handler
	min slog.Level
}

func (h levelHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return level >= h.min && h.Handler.Enabled(ctx, level)
}

func (h levelHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return levelHandler{h.Handler.WithAttrs(attrs), h.min}
}

func (h levelHandler) WithGroup(name string) slog.Handler {
	return levelHandler{h.Handler.WithGroup(name), h.min}
}
