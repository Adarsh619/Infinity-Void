package obs

import (
	"net/http"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// TraceHandler wraps h in one server span per request. It records only the
// method and path, like the access log: no client IP, query string or user
// agent (otelhttp exports all three, and trusts X-Forwarded-For). An incoming
// traceparent is continued via prop.
func TraceHandler(tp trace.TracerProvider, prop propagation.TextMapPropagator, h http.Handler) http.Handler {
	tr := tp.Tracer("github.com/Adarsh619/infinity-void")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := prop.Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		ctx, span := tr.Start(ctx, "gateway",
			trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(
				attribute.String("http.request.method", r.Method),
				attribute.String("url.path", r.URL.Path),
			))
		defer span.End()
		h.ServeHTTP(w, r.WithContext(ctx))
	})
}
