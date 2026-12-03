package logger

import (
	"context"
	"sync/atomic"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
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

	zapFields = appendTrace(ctx, zapFields)
	if l.export {
		// otelzap reads the context, while local encoders skip this field.
		zapFields = append(zapFields, zap.Field{Type: zapcore.SkipType, Interface: ctx})
	}
	check.Write(zapFields...)
}

func appendTrace(ctx context.Context, fields []zap.Field) []zap.Field {
	span := trace.SpanFromContext(ctx)
	sc := span.SpanContext()
	if sc.HasTraceID() {
		fields = append(fields, zap.String("trace_id", sc.TraceID().String()))
	}
	if sc.HasSpanID() {
		fields = append(fields, zap.String("span_id", sc.SpanID().String()))
	}
	if spanIns, ok := span.(sdktrace.ReadWriteSpan); ok {
		fields = append(fields, zap.String("span_name", spanIns.Name()))
		if parent := spanIns.Parent(); parent.HasSpanID() {
			fields = append(fields, zap.String("parent_span_id", parent.SpanID().String()))
		}
	}
	return fields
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
