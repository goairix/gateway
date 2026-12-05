package logger

import (
	"context"
	"sync/atomic"

	"github.com/goairix/observability/otelzap"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

type logger struct {
	raw    *zap.Logger
	caller *zap.Logger
	export bool
}

type Field struct {
	Key   string
	Value interface{}
}

// ErrorField 错误堆栈
func ErrorField(err error) Field {
	return Field{Key: "error_field", Value: err}
}

func AddField(key string, value interface{}) Field {
	return Field{Key: key, Value: value}
}

func ZapLogger() *zap.Logger {
	return current.Load().raw
}

var current atomic.Pointer[logger]

// InitLogger 初始化日志
func InitLogger(debug bool) {
	level := zapcore.InfoLevel
	if debug {
		level = zapcore.DebugLevel
	}
	l, _, err := newZapLogger(debug, level, nil)
	if err != nil {
		panic(err)
	}
	current.Store(l)
}

func (l *logger) log(ctx context.Context, level zapcore.Level, message string, fields ...Field) {
	check := l.caller.Check(level, message)
	if check == nil {
		return
	}
	zapFields := make([]zap.Field, 0, len(fields)+3)
	for _, field := range fields {
		if field.Key == "error_field" {
			zapFields = append(zapFields, zap.Error(field.Value.(error)))
		} else {
			zapFields = append(zapFields, zap.Any(field.Key, field.Value))
		}
	}

	zapFields = otelzap.AppendTraceFields(ctx, zapFields, l.export)
	check.Write(zapFields...)
}

func Debug(ctx context.Context, message string, fields ...Field) {
	current.Load().log(ctx, zapcore.DebugLevel, message, fields...)
}

func Info(ctx context.Context, message string, fields ...Field) {
	current.Load().log(ctx, zapcore.InfoLevel, message, fields...)
}

func Warn(ctx context.Context, message string, fields ...Field) {
	current.Load().log(ctx, zapcore.WarnLevel, message, fields...)
}

func Error(ctx context.Context, message string, fields ...Field) {
	current.Load().log(ctx, zapcore.ErrorLevel, message, fields...)
}

func Fatal(ctx context.Context, message string, fields ...Field) {
	current.Load().log(ctx, zapcore.FatalLevel, message, fields...)
}

func Panic(ctx context.Context, message string, fields ...Field) {
	current.Load().log(ctx, zapcore.PanicLevel, message, fields...)
}

func WithOptions(opts ...zap.Option) *zap.Logger {
	return current.Load().raw.WithOptions(opts...)
}
