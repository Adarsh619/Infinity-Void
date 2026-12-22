package obs

import (
	"context"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func newTest(t *testing.T) (*Metrics, *sdkmetric.ManualReader) {
	t.Helper()
	r := sdkmetric.NewManualReader()
	m, err := NewMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(r)))
	if err != nil {
		t.Fatal(err)
	}
	return m, r
}

func collect(t *testing.T, r *sdkmetric.ManualReader) map[string]metricdata.Aggregation {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := r.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	out := map[string]metricdata.Aggregation{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			out[m.Name] = m.Data
		}
	}
	return out
}

// sumFor returns the counter value whose attributes equal want exactly.
func sumFor(t *testing.T, data metricdata.Aggregation, want ...attribute.KeyValue) int64 {
	t.Helper()
	s, ok := data.(metricdata.Sum[int64])
	if !ok {
		t.Fatalf("not an int64 sum: %T", data)
	}
	set := attribute.NewSet(want...)
	for _, dp := range s.DataPoints {
		if dp.Attributes.Equals(&set) {
			return dp.Value
		}
	}
	return 0
}

func TestRequestCounter(t *testing.T) {
	m, r := newTest(t)
	ctx := context.Background()
	m.Request(ctx, "/api", OutcomeAllowed)
	m.Request(ctx, "/api", OutcomeAllowed)
	m.Request(ctx, "none", OutcomeNoRoute)

	data := collect(t, r)["iv_requests_total"]
	if got := sumFor(t, data, attribute.String("route", "/api"), attribute.String("outcome", "allowed")); got != 2 {
		t.Fatalf("/api allowed = %d, want 2", got)
	}
	if got := sumFor(t, data, attribute.String("route", "none"), attribute.String("outcome", "no_route")); got != 1 {
		t.Fatalf("none no_route = %d, want 1", got)
	}
}

func TestOtherInstruments(t *testing.T) {
	m, r := newTest(t)
	ctx := context.Background()
	m.LimiterDuration(ctx, "/api", 3*time.Millisecond)
	m.StoreError(ctx)
	m.FailOpen(ctx, "/api")
	m.Reload(ctx, true)
	m.Reload(ctx, false)

	got := collect(t, r)
	h, ok := got["iv_limiter_duration_seconds"].(metricdata.Histogram[float64])
	if !ok || len(h.DataPoints) != 1 || h.DataPoints[0].Count != 1 {
		t.Fatalf("iv_limiter_duration_seconds = %#v", got["iv_limiter_duration_seconds"])
	}
	if s := h.DataPoints[0].Sum; s < 0.0029 || s > 0.0031 {
		t.Fatalf("duration sum = %v s, want 0.003", s)
	}
	// Buckets must resolve sub-millisecond to ~1 s decisions; the OTel default
	// (0, 5, 10, ... in seconds) would put every decision in one bucket.
	b := h.DataPoints[0].Bounds
	subMs := false
	for _, v := range b {
		if v > 0 && v <= 0.001 {
			subMs = true
		}
	}
	if !subMs || b[len(b)-1] < 1 || b[len(b)-1] > 10 {
		t.Fatalf("histogram bounds = %v, want a bound in (0, 1ms] and a top bound in [1s, 10s]", b)
	}
	if v := sumFor(t, got["iv_store_errors_total"]); v != 1 {
		t.Fatalf("iv_store_errors_total = %d", v)
	}
	if v := sumFor(t, got["iv_fail_open_total"], attribute.String("route", "/api")); v != 1 {
		t.Fatalf("iv_fail_open_total = %d", v)
	}
	if v := sumFor(t, got["iv_config_reloads_total"], attribute.String("result", "success")); v != 1 {
		t.Fatalf("reloads success = %d", v)
	}
	if v := sumFor(t, got["iv_config_reloads_total"], attribute.String("result", "failure")); v != 1 {
		t.Fatalf("reloads failure = %d", v)
	}
}

func TestNilMetricsIsNoop(t *testing.T) {
	var m *Metrics
	ctx := context.Background()
	m.Request(ctx, "/api", OutcomeAllowed)
	m.LimiterDuration(ctx, "/api", time.Millisecond)
	m.StoreError(ctx)
	m.FailOpen(ctx, "/api")
	m.Reload(ctx, true)
}

func TestOutcomeStrings(t *testing.T) {
	got := []string{OutcomeAllowed, OutcomeRateLimited, OutcomePreauthLimited, OutcomeUnauthorized,
		OutcomeBadRequest, OutcomeNoRoute, OutcomeLimiterError}
	want := []string{"allowed", "rate_limited", "preauth_limited", "unauthorized",
		"bad_request", "no_route", "limiter_error"}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("outcome %d = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestTruncateIP(t *testing.T) {
	cases := map[string]string{
		"203.0.113.9":         "203.0.113.0/24",
		"2001:db8:abcd:12::1": "2001:db8:abcd::/48",
		"::ffff:203.0.113.9":  "203.0.113.0/24",
		"not-an-ip":           "unknown",
		"":                    "unknown",
	}
	for in, want := range cases {
		if got := TruncateIP(in); got != want {
			t.Errorf("TruncateIP(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRLSInstruments(t *testing.T) {
	m, r := newTest(t)
	ctx := context.Background()
	m.RLSRequest(ctx, "edge", "ok")
	m.RLSDescriptor(ctx, "edge", "rls.p", "over_limit")
	m.RLSDuration(ctx, "edge", 2*time.Millisecond)
	got := collect(t, r)
	if n := sumFor(t, got["iv_rls_requests_total"], attribute.String("domain", "edge"), attribute.String("code", "ok")); n != 1 {
		t.Errorf("requests = %d, want 1", n)
	}
	if n := sumFor(t, got["iv_rls_descriptors_total"], attribute.String("domain", "edge"),
		attribute.String("policy", "rls.p"), attribute.String("outcome", "over_limit")); n != 1 {
		t.Errorf("descriptors = %d, want 1", n)
	}
	h, isHist := got["iv_rls_request_duration_seconds"].(metricdata.Histogram[float64])
	if !isHist || len(h.DataPoints) != 1 || h.DataPoints[0].Sum != 0.002 {
		t.Errorf("duration = %+v, want one 2ms sample in seconds", got["iv_rls_request_duration_seconds"])
	}

	m.ControlRequest(ctx, "GET /v1/audit", 200)
	if n := sumFor(t, collect(t, r)["iv_control_requests_total"], attribute.String("route", "GET /v1/audit"), attribute.Int("code", 200)); n != 1 {
		t.Errorf("control requests = %d, want 1", n)
	}

	var off *Metrics // metrics are optional
	off.ControlRequest(ctx, "none", 404)
	off.RLSRequest(ctx, "d", "ok")
	off.RLSDescriptor(ctx, "d", "p", "ok")
	off.RLSDuration(ctx, "d", time.Millisecond)
}

func TestControlPoll(t *testing.T) {
	m, r := newTest(t)
	ctx := context.Background()
	last := func() float64 {
		t.Helper()
		g, ok := collect(t, r)["iv_control_last_success_timestamp_seconds"].(metricdata.Gauge[float64])
		if !ok || len(g.DataPoints) != 1 {
			t.Fatalf("gauge = %+v", g)
		}
		return g.DataPoints[0].Value
	}
	m.ControlPoll(ctx, "error")
	if v := last(); v != 0 {
		t.Errorf("before the first success = %v, want 0, so that an alert on its age fires", v)
	}
	m.ControlPoll(ctx, "changed")
	v := last()
	if age := time.Since(time.Unix(int64(v), 0)); age < -time.Second || age > time.Minute {
		t.Errorf("timestamp = %v", v)
	}
	m.ControlPoll(ctx, "error")
	if last() != v {
		t.Error("an error moved the timestamp")
	}
	m.ControlPoll(ctx, "unchanged")
	data := collect(t, r)["iv_control_polls_total"]
	for result, want := range map[string]int64{"changed": 1, "unchanged": 1, "error": 2} {
		if got := sumFor(t, data, attribute.String("result", result)); got != want {
			t.Errorf("%s = %d, want %d", result, got, want)
		}
	}
	(*Metrics)(nil).ControlPoll(ctx, "error") // must not panic
}

// increase() in Prometheus misses a series that starts at 1, so an alert on
// the first failed reload needs the series to be there, at 0, from the start.
func TestReloadsStartAtZero(t *testing.T) {
	_, r := newTest(t)
	s, ok := collect(t, r)["iv_config_reloads_total"].(metricdata.Sum[int64])
	if !ok || len(s.DataPoints) != 2 || s.DataPoints[0].Value != 0 || s.DataPoints[1].Value != 0 {
		t.Errorf("iv_config_reloads_total = %+v, want success and failure at 0", s)
	}
}
