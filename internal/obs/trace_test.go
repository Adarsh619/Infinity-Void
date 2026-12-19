package obs

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func recordSpan(t *testing.T, r *http.Request) sdktrace.ReadOnlySpan {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	h := TraceHandler(tp, propagation.TraceContext{}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	h.ServeHTTP(httptest.NewRecorder(), r)
	spans := rec.Ended()
	if len(spans) != 1 {
		t.Fatalf("spans = %d, want 1", len(spans))
	}
	return spans[0]
}

// Spans must carry no more than the access log: no IP, query or user agent.
func TestTraceHandlerRedacts(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/echo/x?api_key=SECRET", nil)
	r.RemoteAddr = "203.0.113.9:1234"
	r.Header.Set("X-Forwarded-For", "1.2.3.4")
	r.Header.Set("User-Agent", "agent/1.0")
	s := recordSpan(t, r)

	var all []string
	for _, kv := range s.Attributes() {
		all = append(all, string(kv.Key)+"="+kv.Value.String())
	}
	joined := strings.Join(all, " ")
	for _, leak := range []string{"SECRET", "api_key", "203.0.113.9", "1.2.3.4", "agent/1.0"} {
		if strings.Contains(joined, leak) || strings.Contains(s.Name(), leak) {
			t.Errorf("span leaks %q: name=%q attrs=%s", leak, s.Name(), joined)
		}
	}
	if !strings.Contains(joined, "http.request.method=GET") || !strings.Contains(joined, "url.path=/echo/x") {
		t.Errorf("span attrs = %s, want method and path", joined)
	}
	if s.Name() != "gateway" {
		t.Errorf("span name = %q, want constant \"gateway\"", s.Name())
	}
}

// An incoming W3C traceparent continues the caller's trace.
func TestTraceHandlerContinuesTrace(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	s := recordSpan(t, r)
	if got := s.SpanContext().TraceID().String(); got != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("trace id = %s, want the caller's", got)
	}
}
