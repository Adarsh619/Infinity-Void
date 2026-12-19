package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/Adarsh619/infinity-void/internal/config"
	"github.com/Adarsh619/infinity-void/internal/limiter"
	"github.com/Adarsh619/infinity-void/internal/limiter/local"
	"github.com/Adarsh619/infinity-void/internal/obs"
)

func testMetrics(t *testing.T) (*obs.Metrics, *sdkmetric.ManualReader) {
	t.Helper()
	r := sdkmetric.NewManualReader()
	m, err := obs.NewMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(r)))
	if err != nil {
		t.Fatal(err)
	}
	return m, r
}

// series returns name's int64 sum data points as "k=v,k=v" -> value.
func series(t *testing.T, r *sdkmetric.ManualReader, name string) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := r.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	out := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				var parts []string
				for _, kv := range dp.Attributes.ToSlice() {
					parts = append(parts, string(kv.Key)+"="+kv.Value.String())
				}
				out[strings.Join(parts, ",")] = dp.Value
			}
		}
	}
	return out
}

func TestMetricsOutcomes(t *testing.T) {
	a, _ := upstream(t, "A")
	cases := []struct {
		name    string
		cfg     *config.Config
		lim     limiter.Limiter
		path    string
		hdr     http.Header
		repeat  int // requests sent; the last one is the one being classified
		outcome string
		route   string
	}{
		{"allowed", &config.Config{Routes: []config.Route{cfgRoute("/api", a.URL, "ip", "p", 10)}}, local.New(nil), "/api", nil, 1, obs.OutcomeAllowed, "/api"},
		{"rate limited", &config.Config{Routes: []config.Route{cfgRoute("/api", a.URL, "ip", "p", 1)}}, local.New(nil), "/api", nil, 2, obs.OutcomeRateLimited, "/api"},
		{"preauth limited", &config.Config{Preauth: preauthPolicy(1), Routes: []config.Route{cfgRoute("/api", a.URL, "ip", "p", 10)}}, local.New(nil), "/api", nil, 2, obs.OutcomePreauthLimited, "none"},
		{"unauthorized", &config.Config{Routes: []config.Route{cfgRoute("/api", a.URL, "api_key", "p", 10)}}, local.New(nil), "/api", apiKey("nope"), 1, obs.OutcomeUnauthorized, "/api"},
		{"bad request", &config.Config{Routes: []config.Route{cfgRoute("/api", a.URL, "ip", "p", 10)}}, local.New(nil), "/api/./x", nil, 1, obs.OutcomeBadRequest, "none"},
		{"no route", &config.Config{Routes: []config.Route{cfgRoute("/api", a.URL, "ip", "p", 10)}}, local.New(nil), "/nope", nil, 1, obs.OutcomeNoRoute, "none"},
		{"limiter error", &config.Config{Routes: []config.Route{cfgRoute("/api", a.URL, "ip", "p", 10)}}, failingLimiter{}, "/api", nil, 1, obs.OutcomeLimiterError, "/api"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, r := testMetrics(t)
			h := authGateway(t, tc.cfg, tc.lim, Options{Keys: testKeys(t), Preauth: local.New(nil), Metrics: m})
			for range tc.repeat {
				doReq(h, tc.path, tc.hdr)
			}
			want := fmt.Sprintf("outcome=%s,route=%s", tc.outcome, tc.route)
			if got := series(t, r, "iv_requests_total"); got[want] != 1 {
				t.Fatalf("iv_requests_total = %v, want %s=1", got, want)
			}
		})
	}
}

// Attackers spraying random paths must not create one metric series each.
func TestMetricsUnmatchedRouteIsNone(t *testing.T) {
	a, _ := upstream(t, "A")
	m, r := testMetrics(t)
	h := authGateway(t, &config.Config{Routes: []config.Route{cfgRoute("/api", a.URL, "ip", "p", 10)}}, local.New(nil), Options{Metrics: m})
	for i := range 50 {
		doReq(h, fmt.Sprintf("/spray-%d", i), nil)
	}
	got := series(t, r, "iv_requests_total")
	if len(got) != 1 || got["outcome=no_route,route=none"] != 50 {
		t.Fatalf("series = %v, want only outcome=no_route,route=none=50", got)
	}
}

func TestFailOpenCounted(t *testing.T) {
	a, _ := upstream(t, "A")
	m, r := testMetrics(t)
	tiered := &limiter.Tiered{Local: local.New(nil), Global: failingLimiter{}}
	h := authGateway(t, &config.Config{Routes: []config.Route{cfgRoute("/api", a.URL, "ip", "p", 10)}}, tiered, Options{Metrics: m})
	if rec := doReq(h, "/api", nil); rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 (fail-open)", rec.Code)
	}
	if got := series(t, r, "iv_fail_open_total"); got["route=/api"] != 1 {
		t.Fatalf("iv_fail_open_total = %v", got)
	}
}

func logGateway(t *testing.T) (http.Handler, *bytes.Buffer) {
	t.Helper()
	a, _ := upstream(t, "A")
	var buf bytes.Buffer
	cfg := &config.Config{Routes: []config.Route{cfgRoute("/api", a.URL, "api_key", "p", 10)}}
	h := authGateway(t, cfg, local.New(nil), Options{Keys: testKeys(t), AccessLog: slog.New(slog.NewJSONHandler(&buf, nil))})
	return h, &buf
}

func TestAccessLogLine(t *testing.T) {
	h, buf := logGateway(t)
	doReq(h, "/api?secret=q1", apiKey(keyA))
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("got %d log lines, want 1:\n%s", len(lines), buf.String())
	}
	var e map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &e); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"msg": "request", "method": "GET", "path": "/api", "route": "/api",
		"status": float64(200), "outcome": "allowed", "client": "203.0.113.0/24", "key_id": "k-a",
	}
	for k, v := range want {
		if e[k] != v {
			t.Errorf("%s = %v, want %v", k, e[k], v)
		}
	}
	if d, ok := e["duration_ms"].(float64); !ok || d < 0 {
		t.Errorf("duration_ms = %v", e["duration_ms"])
	}
}

func TestAccessLogRedaction(t *testing.T) {
	h, buf := logGateway(t)
	doReq(h, "/api?secret=q1", apiKey(keyA))
	doReq(h, "/api?secret=q1", apiKey("wrong-key-value"))
	out := buf.String()
	for _, leak := range []string{keyA, "wrong-key-value", "203.0.113.9", testHasher.Sum(keyA), "q1", "secret"} {
		if strings.Contains(out, leak) {
			t.Errorf("access log contains %q:\n%s", leak, out)
		}
	}
	if !strings.Contains(out, `"outcome":"unauthorized"`) || strings.Count(out, `"key_id"`) != 1 {
		t.Errorf("want one key_id (authenticated request only) and an unauthorized line:\n%s", out)
	}
}

func TestNoObservabilityByDefault(t *testing.T) {
	a, _ := upstream(t, "A")
	h := gateway(t, local.New(nil), cfgRoute("/api", a.URL, "ip", "p", 10))
	if rec := doReq(h, "/api", nil); rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
}

// A fail-closed store outage is an outage, not throttling.
func TestFailClosedIsLimiterError(t *testing.T) {
	a, _ := upstream(t, "A")
	m, r := testMetrics(t)
	route := cfgRoute("/api", a.URL, "ip", "p", 10)
	route.Policy.FailOpen = false
	tiered := &limiter.Tiered{Local: local.New(nil), Global: failingLimiter{}}
	h := authGateway(t, &config.Config{Routes: []config.Route{route}}, tiered, Options{Metrics: m})
	if rec := doReq(h, "/api", nil); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status %d, want 429 (fail-closed)", rec.Code)
	}
	if got := series(t, r, "iv_requests_total"); got["outcome=limiter_error,route=/api"] != 1 || len(got) != 1 {
		t.Fatalf("iv_requests_total = %v, want only outcome=limiter_error,route=/api=1", got)
	}
}

// ReverseProxy panics with http.ErrAbortHandler when the upstream dies
// mid-body; the request must still be counted and logged.
func TestAbortedProxyStillObserved(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "1000")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("partial"))
		w.(http.Flusher).Flush()
		conn, _, _ := w.(http.Hijacker).Hijack()
		_ = conn.Close()
	}))
	t.Cleanup(up.Close)
	m, r := testMetrics(t)
	var buf bytes.Buffer
	h := authGateway(t, &config.Config{Routes: []config.Route{cfgRoute("/api", up.URL, "ip", "p", 10)}}, local.New(nil),
		Options{Metrics: m, AccessLog: slog.New(slog.NewJSONHandler(&buf, nil))})

	req := httptest.NewRequest(http.MethodGet, "/api", nil)
	req.RemoteAddr = "203.0.113.9:1234"
	// Only a real server context makes ReverseProxy panic on copy errors.
	req = req.WithContext(context.WithValue(req.Context(), http.ServerContextKey, &http.Server{}))
	func() {
		defer func() {
			if p := recover(); p != http.ErrAbortHandler {
				t.Fatalf("recovered %v, want http.ErrAbortHandler re-raised", p)
			}
		}()
		h.ServeHTTP(httptest.NewRecorder(), req)
	}()
	if got := series(t, r, "iv_requests_total"); got["outcome=allowed,route=/api"] != 1 {
		t.Fatalf("iv_requests_total = %v, want the aborted request counted", got)
	}
	if !strings.Contains(buf.String(), `"msg":"request"`) {
		t.Fatalf("no access log line for the aborted request: %q", buf.String())
	}
}

// Through a real server, an oversized chunked body must still make the
// server close the connection (MaxBytesReader needs the server's own writer).
func TestOversizedChunkedBodyClosesConnection(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
	}))
	t.Cleanup(up.Close)
	gw := httptest.NewServer(authGateway(t, &config.Config{Routes: []config.Route{cfgRoute("/api", up.URL, "ip", "p", 10)}}, local.New(nil), Options{}))
	t.Cleanup(gw.Close)

	req, _ := http.NewRequest(http.MethodPost, gw.URL+"/api", io.LimitReader(zeros{}, maxBodyBytes+1024))
	req.ContentLength = -1 // chunked
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if !resp.Close {
		t.Fatalf("server kept the connection open after a %d-byte body (status %d)", maxBodyBytes+1024, resp.StatusCode)
	}
}
