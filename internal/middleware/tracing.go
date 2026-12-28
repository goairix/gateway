package middleware

import (
	"net/http"
	"strings"

	"github.com/goairix/observability/httptrace"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// NewTracing 接续上游链路，并将网关 span 注入普通请求、SSE 请求和 WebSocket 握手。
// trustLegacy 默认 false，防止外部未信任客户端伪造 X-Trace-Id 强制 100% 采样导致 OTLP DoS；
// 内网可信场景可通过 trustLegacy = true 开启旧版 X-Trace-Id 续接。
func NewTracing(trustLegacy ...bool) Middleware {
	allowLegacy := len(trustLegacy) > 0 && trustLegacy[0]
	return func(next http.Handler) http.Handler {
		handler := httptrace.NewHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
				// W3C 传播器只写入非空值，先清除上游可能遗留的无效字段。
				r.Header.Del("Tracestate")
				r.Header.Del("Baggage")
				carrier := propagation.HeaderCarrier(r.Header)
				propagation.TraceContext{}.Inject(ctx, carrier)
				propagation.Baggage{}.Inject(ctx, carrier)
				r.Header.Set("X-Trace-Id", sc.TraceID().String())
				r.Header.Set("X-Span-Id", sc.SpanID().String())
			}
			next.ServeHTTP(w, r)
		}), otel.GetTracerProvider())

		if !allowLegacy {
			return handler
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handler.ServeHTTP(w, withLegacyParent(r))
		})
	}
}

// 旧客户端可能只提供 Trace ID。仅在开启 trustLegacy 时续接，并由 httptrace 优先提取有效的 W3C 父级。
func withLegacyParent(r *http.Request) *http.Request {
	raw := r.Header.Get("X-Trace-Id")
	if len(raw) != 32 || trace.SpanContextFromContext(r.Context()).HasTraceID() {
		return r
	}
	traceID, err := trace.TraceIDFromHex(strings.ToLower(raw))
	if err != nil {
		return r
	}
	spanID, _ := trace.SpanIDFromHex(r.Header.Get("X-Span-Id"))
	parent := trace.NewSpanContext(trace.SpanContextConfig{TraceID: traceID, SpanID: spanID, TraceFlags: trace.FlagsSampled})
	return r.WithContext(trace.ContextWithRemoteSpanContext(r.Context(), parent))
}
