package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestTracing(t *testing.T) {
	const w3cID = "abcdef1234567890abcdef1234567890"
	const legacyID = "abcdef1111111111abcdef1111111111"
	const w3cSpan = "00f067aa0ba902b7"
	const legacySpan = "00f0111111111111"
	const traceparent = "00-" + w3cID + "-" + w3cSpan + "-01"
	const state = "vendor=value"

	for _, tc := range []struct {
		name, traceparent, traceID, spanID string
		wantID, wantParentSpan, wantState  string
	}{
		{name: "new trace"},
		{name: "invalid legacy", traceID: "invalid"},
		{name: "lone legacy ID", traceID: strings.ToUpper(legacyID), wantID: legacyID},
		{name: "legacy pair", traceID: legacyID, spanID: legacySpan, wantID: legacyID, wantParentSpan: legacySpan},
		{name: "invalid W3C", traceparent: "invalid", traceID: legacyID, wantID: legacyID},
		{name: "W3C", traceparent: traceparent, wantID: w3cID, wantParentSpan: w3cSpan, wantState: state},
		{name: "W3C precedes legacy pair", traceparent: traceparent, traceID: legacyID, spanID: legacySpan, wantID: w3cID, wantParentSpan: w3cSpan, wantState: state},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := tracetest.NewSpanRecorder()
			tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
			defer tp.Shutdown(t.Context())
			previous := otel.GetTracerProvider()
			otel.SetTracerProvider(tp)
			defer otel.SetTracerProvider(previous)

			handler := NewTracing(true)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sc := trace.SpanContextFromContext(r.Context())
				forwarded := propagation.TraceContext{}.Extract(t.Context(), propagation.HeaderCarrier(r.Header))
				parent := trace.SpanContextFromContext(forwarded)
				if !sc.IsValid() || parent.TraceID() != sc.TraceID() || parent.SpanID() != sc.SpanID() ||
					r.Header.Get("X-Trace-Id") != sc.TraceID().String() || r.Header.Get("X-Span-Id") != sc.SpanID().String() {
					t.Errorf("forwarded headers %v, active span %v", r.Header, sc)
				}
				if got := r.Header.Get("Tracestate"); got != tc.wantState {
					t.Errorf("tracestate = %q, want %q", got, tc.wantState)
				}
				if r.Header.Get("Baggage") != "tenant=demo" || baggage.FromContext(r.Context()).Member("tenant").Value() != "demo" {
					t.Error("missing baggage")
				}
				r.Pattern = "/api/"
				w.WriteHeader(http.StatusBadGateway)
			}))
			req := httptest.NewRequest(http.MethodGet, "/api/42", nil)
			req.Header.Set("Traceparent", tc.traceparent)
			req.Header.Set("Tracestate", state)
			req.Header.Set("Baggage", "tenant=demo")
			req.Header.Set("X-Trace-Id", tc.traceID)
			req.Header.Set("X-Span-Id", tc.spanID)
			handler.ServeHTTP(httptest.NewRecorder(), req)

			if len(rec.Ended()) != 1 {
				t.Fatalf("recorded %d spans, want 1", len(rec.Ended()))
			}
			span := rec.Ended()[0]
			if span.Name() != "GET /api/" || span.SpanKind() != trace.SpanKindServer || span.Status().Code != codes.Error {
				t.Errorf("span name %q, kind %v, status %v", span.Name(), span.SpanKind(), span.Status())
			}
			if tc.wantID != "" && span.SpanContext().TraceID().String() != tc.wantID {
				t.Errorf("trace ID = %s, want %s", span.SpanContext().TraceID(), tc.wantID)
			}
			parent := span.Parent()
			if tc.wantParentSpan != "" {
				if !parent.IsRemote() || parent.SpanID().String() != tc.wantParentSpan || parent.SpanID() == span.SpanContext().SpanID() {
					t.Errorf("parent span = %v, gateway span = %v", parent, span.SpanContext())
				}
			} else if parent.HasSpanID() {
				t.Errorf("unexpected parent span ID %s", parent.SpanID())
			}
		})
	}
}
