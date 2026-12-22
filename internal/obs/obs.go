// Package obs owns the gateway's OpenTelemetry metric instruments and the
// privacy helpers used by access logs. A nil *Metrics is valid: every
// method is a no-op, so observability stays optional.
package obs

import (
	"context"
	"net/netip"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Request outcomes: the only values of the "outcome" label.
const (
	OutcomeAllowed        = "allowed"
	OutcomeRateLimited    = "rate_limited"
	OutcomeShadowLimited  = "shadow_limited" // a shadow policy would have denied; served anyway
	OutcomePreauthLimited = "preauth_limited"
	OutcomeUnauthorized   = "unauthorized"
	OutcomeBadRequest     = "bad_request"
	OutcomeNoRoute        = "no_route"
	OutcomeLimiterError   = "limiter_error"
)

// latencyBuckets are seconds: 100µs..1s. The OTel default (0, 5, 10, ...) is useless at ms scale.
var latencyBuckets = metric.WithExplicitBucketBoundaries(0.0001, 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1)

// Metrics holds the instruments named in the Phase 2b spec.
type Metrics struct {
	requests    metric.Int64Counter
	limiterDur  metric.Float64Histogram
	storeErrors metric.Int64Counter
	failOpen    metric.Int64Counter
	reloads     metric.Int64Counter
	shadow      metric.Int64Counter

	rlsRequests    metric.Int64Counter
	rlsDescriptors metric.Int64Counter
	rlsDur         metric.Float64Histogram

	controlRequests metric.Int64Counter

	controlPolls   metric.Int64Counter
	controlLast    metric.Float64Gauge
	controlReached atomic.Bool
}

// NewMetrics creates the instruments on mp.
func NewMetrics(mp metric.MeterProvider) (*Metrics, error) {
	meter := mp.Meter("github.com/Adarsh619/infinity-void")
	m := &Metrics{}
	var err error
	if m.requests, err = meter.Int64Counter("iv_requests_total",
		metric.WithDescription("Requests by route prefix and outcome.")); err != nil {
		return nil, err
	}
	if m.limiterDur, err = meter.Float64Histogram("iv_limiter_duration_seconds", metric.WithUnit("s"),
		metric.WithDescription("Route limiter decision latency."),
		latencyBuckets); err != nil {
		return nil, err
	}
	if m.storeErrors, err = meter.Int64Counter("iv_store_errors_total",
		metric.WithDescription("Global (Valkey) limiter errors.")); err != nil {
		return nil, err
	}
	if m.failOpen, err = meter.Int64Counter("iv_fail_open_total",
		metric.WithDescription("Requests admitted because the store failed and the policy fails open.")); err != nil {
		return nil, err
	}
	if m.reloads, err = meter.Int64Counter("iv_config_reloads_total",
		metric.WithDescription("Config reload attempts by result.")); err != nil {
		return nil, err
	}
	if m.shadow, err = meter.Int64Counter("iv_shadow_denials_total",
		metric.WithDescription("Denials a shadow (observe-only) policy would have enforced, by policy.")); err != nil {
		return nil, err
	}
	if m.rlsRequests, err = meter.Int64Counter("iv_rls_requests_total",
		metric.WithDescription("ShouldRateLimit calls by domain and code.")); err != nil {
		return nil, err
	}
	if m.rlsDescriptors, err = meter.Int64Counter("iv_rls_descriptors_total",
		metric.WithDescription("Descriptor decisions by domain, policy and outcome.")); err != nil {
		return nil, err
	}
	if m.rlsDur, err = meter.Float64Histogram("iv_rls_request_duration_seconds", metric.WithUnit("s"),
		metric.WithDescription("ShouldRateLimit latency."), latencyBuckets); err != nil {
		return nil, err
	}
	if m.controlRequests, err = meter.Int64Counter("iv_control_requests_total",
		metric.WithDescription("Admin API requests by route pattern and status code.")); err != nil {
		return nil, err
	}
	if m.controlPolls, err = meter.Int64Counter("iv_control_polls_total",
		metric.WithDescription("Polls of the control plane by result.")); err != nil {
		return nil, err
	}
	if m.controlLast, err = meter.Float64Gauge("iv_control_last_success_timestamp_seconds", metric.WithUnit("s"),
		metric.WithDescription("When the control plane last answered, as Unix time; 0 = not since the start.")); err != nil {
		return nil, err
	}
	for _, result := range []string{"success", "failure"} { // so that an alert sees the first failure as an increase
		m.reloads.Add(context.Background(), 0, metric.WithAttributes(attribute.String("result", result)))
	}
	return m, nil
}

// Request counts one finished request. route is the matched prefix or "none".
func (m *Metrics) Request(ctx context.Context, route, outcome string) {
	if m == nil {
		return
	}
	m.requests.Add(ctx, 1, metric.WithAttributes(attribute.String("route", route), attribute.String("outcome", outcome)))
}

// LimiterDuration records how long the route limiter took to decide.
func (m *Metrics) LimiterDuration(ctx context.Context, route string, d time.Duration) {
	if m == nil {
		return
	}
	m.limiterDur.Record(ctx, d.Seconds(), metric.WithAttributes(attribute.String("route", route)))
}

// StoreError counts a global limiter (store) error.
func (m *Metrics) StoreError(ctx context.Context) {
	if m == nil {
		return
	}
	m.storeErrors.Add(ctx, 1)
}

// FailOpen counts a request admitted only because the store failed open.
func (m *Metrics) FailOpen(ctx context.Context, route string) {
	if m == nil {
		return
	}
	m.failOpen.Add(ctx, 1, metric.WithAttributes(attribute.String("route", route)))
}

// ShadowDenial counts a denial a shadow policy would have enforced. It is
// recorded when the policy decides, whatever the request's final outcome.
func (m *Metrics) ShadowDenial(ctx context.Context, policy string) {
	if m == nil {
		return
	}
	m.shadow.Add(ctx, 1, metric.WithAttributes(attribute.String("policy", policy)))
}

// RLSRequest counts one ShouldRateLimit call: code is ok, over_limit, invalid, canceled or error.
func (m *Metrics) RLSRequest(ctx context.Context, domain, code string) {
	if m == nil {
		return
	}
	m.rlsRequests.Add(ctx, 1, metric.WithAttributes(attribute.String("domain", domain), attribute.String("code", code)))
}

// RLSDescriptor counts one descriptor decision.
func (m *Metrics) RLSDescriptor(ctx context.Context, domain, policy, outcome string) {
	if m == nil {
		return
	}
	m.rlsDescriptors.Add(ctx, 1, metric.WithAttributes(
		attribute.String("domain", domain), attribute.String("policy", policy), attribute.String("outcome", outcome)))
}

// RLSDuration records how long one ShouldRateLimit call took.
func (m *Metrics) RLSDuration(ctx context.Context, domain string, d time.Duration) {
	if m == nil {
		return
	}
	m.rlsDur.Record(ctx, d.Seconds(), metric.WithAttributes(attribute.String("domain", domain)))
}

// ControlRequest counts one admin API request. route is the endpoint's
// pattern or "none", never the path.
func (m *Metrics) ControlRequest(ctx context.Context, route string, code int) {
	if m == nil {
		return
	}
	m.controlRequests.Add(ctx, 1, metric.WithAttributes(attribute.String("route", route), attribute.Int("code", code)))
}

// ControlPoll counts one poll of the control plane: result is changed,
// unchanged or error. All but error also set the time of the last success.
func (m *Metrics) ControlPoll(ctx context.Context, result string) {
	if m == nil {
		return
	}
	m.controlPolls.Add(ctx, 1, metric.WithAttributes(attribute.String("result", result)))
	if result != "error" {
		m.controlReached.Store(true)
		m.controlLast.Record(ctx, float64(time.Now().Unix()))
	} else if !m.controlReached.Load() {
		m.controlLast.Record(ctx, 0) // a missing series would never trigger an alert
	}
}

// Reload counts a config reload attempt.
func (m *Metrics) Reload(ctx context.Context, ok bool) {
	if m == nil {
		return
	}
	result := "failure"
	if ok {
		result = "success"
	}
	m.reloads.Add(ctx, 1, metric.WithAttributes(attribute.String("result", result)))
}

// TruncateIP returns the /24 (IPv4) or /48 (IPv6) network of ip, or
// "unknown" if ip is not an address. Used so logs never hold a full IP.
func TruncateIP(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return "unknown"
	}
	a = a.Unmap()
	bits := 48
	if a.Is4() {
		bits = 24
	}
	p, err := a.Prefix(bits)
	if err != nil {
		return "unknown"
	}
	return p.String()
}
