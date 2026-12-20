package gateway

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/Adarsh619/infinity-void/internal/config"
	"github.com/Adarsh619/infinity-void/internal/limiter"
	"github.com/Adarsh619/infinity-void/internal/limiter/local"
)

// seenHeaders reads what echoHeaders recorded (nil if nothing arrived).
func seenHeaders(v *atomic.Value) http.Header {
	h, _ := v.Load().(http.Header)
	return h
}

func proxyGateway(t *testing.T, upURL string, trusted []string, o Options) http.Handler {
	t.Helper()
	cfg := &config.Config{TrustedProxies: trusted, Routes: []config.Route{cfgRoute("/api", upURL, "ip", "p", 10)}}
	return authGateway(t, cfg, local.New(nil), o)
}

func reqFrom(remote string, hdr ...string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/api", nil)
	r.RemoteAddr = remote
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	return r
}

func TestUpstreamDownJSON502(t *testing.T) {
	up := httptest.NewServer(http.NotFoundHandler())
	url := up.URL
	up.Close()
	m, mr := testMetrics(t)
	h := proxyGateway(t, url, nil, Options{Metrics: m})
	rec := doReq(h, "/api", nil)
	wantError(t, rec, http.StatusBadGateway, "upstream_unavailable")
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q", ct)
	}
	if got := series(t, mr, "iv_requests_total"); got["outcome=allowed,route=/api"] != 1 {
		t.Fatalf("iv_requests_total = %v, want outcome allowed", got)
	}
}

func TestUpstreamTimeout(t *testing.T) {
	old := responseHeaderTimeout
	responseHeaderTimeout = 50 * time.Millisecond
	t.Cleanup(func() { responseHeaderTimeout = old })
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { time.Sleep(2 * time.Second) }))
	t.Cleanup(up.Close)
	h := proxyGateway(t, up.URL, nil, Options{})
	start := time.Now()
	rec := doReq(h, "/api", nil)
	// Generous bound for slow CI; without the timeout this takes the full 2s.
	if rec.Code != http.StatusBadGateway || time.Since(start) > time.Second {
		t.Fatalf("status %d after %v, want 502 well before the upstream's 2s", rec.Code, time.Since(start))
	}
}

func TestForwardedProtoTrusted(t *testing.T) {
	up, got := echoHeaders(t)
	h := proxyGateway(t, up.URL, []string{"10.0.0.0/8"}, Options{})
	h.ServeHTTP(httptest.NewRecorder(), reqFrom("10.0.0.2:1", "X-Forwarded-Proto", "https", "X-Forwarded-Host", "api.example.com"))
	if seenHeaders(got).Get("X-Forwarded-Proto") != "https" || seenHeaders(got).Get("X-Forwarded-Host") != "api.example.com" {
		t.Fatalf("upstream got proto=%q host=%q", seenHeaders(got).Get("X-Forwarded-Proto"), seenHeaders(got).Get("X-Forwarded-Host"))
	}
}

func TestForwardedProtoUntrusted(t *testing.T) {
	up, got := echoHeaders(t)
	h := proxyGateway(t, up.URL, []string{"10.0.0.0/8"}, Options{})
	h.ServeHTTP(httptest.NewRecorder(), reqFrom("203.0.113.9:1", "X-Forwarded-Proto", "https", "X-Forwarded-Host", "evil.example"))
	if seenHeaders(got).Get("X-Forwarded-Proto") != "http" || seenHeaders(got).Get("X-Forwarded-Host") == "evil.example" {
		t.Fatalf("upstream got proto=%q host=%q", seenHeaders(got).Get("X-Forwarded-Proto"), seenHeaders(got).Get("X-Forwarded-Host"))
	}
}

func TestXRealIPStripped(t *testing.T) {
	up, got := echoHeaders(t)
	h := proxyGateway(t, up.URL, nil, Options{})
	h.ServeHTTP(httptest.NewRecorder(), reqFrom("203.0.113.9:1", "X-Real-IP", "1.2.3.4"))
	if v := seenHeaders(got).Get("X-Real-IP"); v != "" {
		t.Fatalf("X-Real-IP reached upstream: %q", v)
	}
}

func TestUpstreamRateLimitHeadersDropped(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-RateLimit-Limit", "999")
		w.Header().Set("RateLimit", `"x";a=1`)
		w.Header().Set("RateLimit-Policy", `"x";q=1`)
	}))
	t.Cleanup(up.Close)
	h := proxyGateway(t, up.URL, nil, Options{})
	rec := doReq(h, "/api", nil)
	if v := rec.Header().Values("X-RateLimit-Limit"); len(v) != 1 || v[0] != "10" {
		t.Fatalf("X-RateLimit-Limit = %v, want only the gateway's [10]", v)
	}
	if rec.Header().Get("RateLimit") != "" || rec.Header().Get("RateLimit-Policy") != "" {
		t.Fatalf("upstream RateLimit headers leaked: %v", rec.Header())
	}
}

func TestTraceparentPropagated(t *testing.T) {
	up, got := echoHeaders(t)
	h := proxyGateway(t, up.URL, nil, Options{Propagator: propagation.TraceContext{}})
	tid, _ := trace.TraceIDFromHex("0af7651916cd43dd8448eb211c80319c")
	sid, _ := trace.SpanIDFromHex("b7ad6b7169203331")
	sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled})
	r := reqFrom("203.0.113.9:1")
	h.ServeHTTP(httptest.NewRecorder(), r.WithContext(trace.ContextWithSpanContext(r.Context(), sc)))
	if tp := seenHeaders(got).Get("Traceparent"); !strings.Contains(tp, tid.String()) {
		t.Fatalf("traceparent = %q, want trace id %s", tp, tid)
	}
}

type ctxSpyLimiter struct{ err error }

func (s *ctxSpyLimiter) Allow(ctx context.Context, _ string, p limiter.Policy, _ int64) (limiter.Decision, error) {
	s.err = ctx.Err()
	return limiter.Decision{Allowed: true, Limit: p.Burst, Remaining: p.Burst}, nil
}

func TestLimiterIgnoresClientCancel(t *testing.T) {
	spy := &ctxSpyLimiter{}
	up, _ := echoHeaders(t)
	cfg := &config.Config{Routes: []config.Route{cfgRoute("/api", up.URL, "ip", "p", 10)}}
	h := authGateway(t, cfg, spy, Options{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h.ServeHTTP(httptest.NewRecorder(), reqFrom("203.0.113.9:1").WithContext(ctx))
	if spy.err != nil {
		t.Fatalf("limiter saw ctx.Err() = %v, want nil", spy.err)
	}
}

func TestStatusWriter1xx(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Link", "</a.css>; rel=preload")
		w.WriteHeader(http.StatusEarlyHints)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(up.Close)
	var buf bytes.Buffer
	h := proxyGateway(t, up.URL, nil, Options{AccessLog: slog.New(slog.NewJSONHandler(&buf, nil))})
	doReq(h, "/api", nil)
	if !strings.Contains(buf.String(), `"status":200`) {
		t.Fatalf("access log = %q, want status 200", buf.String())
	}
}

func TestClientIPPortAndZone(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("fe80::/10")}
	if got := ClientIP(req("10.0.0.2:1", "1.2.3.4:5678"), trusted); got != "1.2.3.4" {
		t.Fatalf("XFF host:port: got %q, want 1.2.3.4", got)
	}
	if got := ClientIP(req("[fe80::1%eth0]:443", "1.2.3.4"), trusted); got != "1.2.3.4" {
		t.Fatalf("zoned trusted peer: got %q, want 1.2.3.4 (peer trusted, XFF used)", got)
	}
}

// Transport errors quote the upstream URL; the log must not carry its query.
func TestUpstreamErrorLogNoQuery(t *testing.T) {
	up := httptest.NewServer(http.NotFoundHandler())
	url := up.URL
	up.Close()
	var buf bytes.Buffer
	h := proxyGateway(t, url, nil, Options{AccessLog: slog.New(slog.NewJSONHandler(&buf, nil))})
	doReq(h, "/api?token=s3cret", nil)
	if strings.Contains(buf.String(), "s3cret") || !strings.Contains(buf.String(), "upstream error") {
		t.Fatalf("log = %q, want an upstream error line without the query", buf.String())
	}
}

// RFC 7239 Forwarded and "_" spellings of X-Real-IP from an untrusted client
// must not reach the upstream.
func TestSpoofableForwardingHeadersStripped(t *testing.T) {
	up, got := echoHeaders(t)
	h := proxyGateway(t, up.URL, nil, Options{})
	r := reqFrom("203.0.113.9:1", "Forwarded", "for=1.2.3.4;proto=https")
	r.Header["X_Real_IP"] = []string{"1.2.3.4"}
	h.ServeHTTP(httptest.NewRecorder(), r)
	for k := range seenHeaders(got) {
		if lk := strings.ReplaceAll(strings.ToLower(k), "_", "-"); lk == "forwarded" || lk == "x-real-ip" {
			t.Fatalf("%s reached upstream", k)
		}
	}
}
