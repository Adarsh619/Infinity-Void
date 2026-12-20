package gateway

import (
	"context"
	"net/http"
	"testing"

	"github.com/Adarsh619/infinity-void/internal/config"
	"github.com/Adarsh619/infinity-void/internal/limiter"
	"github.com/Adarsh619/infinity-void/internal/limiter/local"
	"github.com/Adarsh619/infinity-void/internal/obs"
)

func shadowRoute(upURL string, burst int64) config.Route {
	r := cfgRoute("/api", upURL, "ip", "p", burst)
	r.Policy.Shadow = true
	return r
}

var rateHeaders = []string{"X-RateLimit-Limit", "X-RateLimit-Remaining", "X-RateLimit-Reset", "RateLimit", "RateLimit-Policy", "Retry-After"}

func TestShadowRouteNeverLimits(t *testing.T) {
	a, hits := upstream(t, "A")
	m, mr := testMetrics(t)
	h := authGateway(t, &config.Config{Routes: []config.Route{shadowRoute(a.URL, 1)}}, local.New(nil), Options{Metrics: m})
	for i := range 3 {
		rec := doReq(h, "/api", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d: status %d, want 200", i+1, rec.Code)
		}
		if i > 0 {
			for _, k := range rateHeaders {
				if v := rec.Header().Get(k); v != "" {
					t.Fatalf("request %d: %s = %q, want absent on a shadow-limited request", i+1, k, v)
				}
			}
		}
	}
	if hits.Load() != 3 {
		t.Fatalf("upstream hits = %d, want 3", hits.Load())
	}
	if got := series(t, mr, "iv_requests_total"); got["outcome=shadow_limited,route=/api"] != 2 {
		t.Fatalf("iv_requests_total = %v, want 2 shadow_limited", got)
	}
}

func TestShadowAllowedKeepsHeaders(t *testing.T) {
	a, _ := upstream(t, "A")
	h := authGateway(t, &config.Config{Routes: []config.Route{shadowRoute(a.URL, 1)}}, local.New(nil), Options{})
	if rec := doReq(h, "/api", nil); rec.Header().Get("X-RateLimit-Limit") != "1" {
		t.Fatalf("allowed shadow request headers = %v, want X-RateLimit-Limit 1", rec.Header())
	}
}

func TestShadowPreauth(t *testing.T) {
	a, hits := upstream(t, "A")
	pre := preauthPolicy(1)
	pre.Shadow = true
	m, mr := testMetrics(t)
	cfg := &config.Config{Preauth: pre, Routes: []config.Route{cfgRoute("/api", a.URL, "ip", "p", 10)}}
	h := authGateway(t, cfg, local.New(nil), Options{Preauth: local.New(nil), Metrics: m})
	doReq(h, "/api", nil)
	if rec := doReq(h, "/api", nil); rec.Code != http.StatusOK || hits.Load() != 2 {
		t.Fatalf("status %d hits %d, want 200 and 2", rec.Code, hits.Load())
	}
	if got := series(t, mr, "iv_requests_total"); got["outcome=shadow_limited,route=/api"] != 1 {
		t.Fatalf("iv_requests_total = %v, want 1 shadow_limited on /api", got)
	}
}

type failClosedLimiter struct{}

func (failClosedLimiter) Allow(context.Context, string, limiter.Policy, int64) (limiter.Decision, error) {
	return limiter.Decision{Allowed: false, Limit: 1, Remaining: -1}, nil
}

func TestShadowFailClosedAdmits(t *testing.T) {
	a, hits := upstream(t, "A")
	m, mr := testMetrics(t)
	h := authGateway(t, &config.Config{Routes: []config.Route{shadowRoute(a.URL, 1)}}, failClosedLimiter{}, Options{Metrics: m})
	if rec := doReq(h, "/api", nil); rec.Code != http.StatusOK || hits.Load() != 1 {
		t.Fatalf("status %d hits %d, want 200 and 1", rec.Code, hits.Load())
	}
	if got := series(t, mr, "iv_requests_total"); got["outcome="+obs.OutcomeShadowLimited+",route=/api"] != 1 {
		t.Fatalf("iv_requests_total = %v", got)
	}
}

// A preauth shadow deny is counted when it happens, even if the request then
// ends as no_route (the key-guessing traffic preauth exists to measure).
func TestShadowPreauthCountedOnAnyOutcome(t *testing.T) {
	a, _ := upstream(t, "A")
	pre := preauthPolicy(1)
	pre.Shadow = true
	m, mr := testMetrics(t)
	cfg := &config.Config{Preauth: pre, Routes: []config.Route{cfgRoute("/api", a.URL, "ip", "p", 10)}}
	h := authGateway(t, cfg, local.New(nil), Options{Preauth: local.New(nil), Metrics: m})
	doReq(h, "/nope", nil)
	wantError(t, doReq(h, "/nope", nil), http.StatusNotFound, "no_route")
	if got := series(t, mr, "iv_shadow_denials_total"); got["policy=preauth-ip"] != 1 {
		t.Fatalf("iv_shadow_denials_total = %v, want policy=preauth-ip 1", got)
	}
}

// Only the shadow policy's headers are hidden: an enforced route limit that
// allows still sends its headers after a preauth shadow deny.
func TestShadowPreauthKeepsRouteHeaders(t *testing.T) {
	a, _ := upstream(t, "A")
	pre := preauthPolicy(1)
	pre.Shadow = true
	cfg := &config.Config{Preauth: pre, Routes: []config.Route{cfgRoute("/api", a.URL, "ip", "p", 10)}}
	h := authGateway(t, cfg, local.New(nil), Options{Preauth: local.New(nil)})
	doReq(h, "/api", nil)
	if rec := doReq(h, "/api", nil); rec.Header().Get("X-RateLimit-Limit") != "10" {
		t.Fatalf("headers = %v, want the enforced route's X-RateLimit-Limit 10", rec.Header())
	}
}

func TestShadowRouteDenialCounted(t *testing.T) {
	a, _ := upstream(t, "A")
	m, mr := testMetrics(t)
	h := authGateway(t, &config.Config{Routes: []config.Route{shadowRoute(a.URL, 1)}}, local.New(nil), Options{Metrics: m})
	doReq(h, "/api", nil)
	doReq(h, "/api", nil)
	if got := series(t, mr, "iv_shadow_denials_total"); got["policy=p"] != 1 {
		t.Fatalf("iv_shadow_denials_total = %v, want policy=p 1", got)
	}
}
