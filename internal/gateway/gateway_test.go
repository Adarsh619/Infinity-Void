package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Adarsh619/infinity-void/internal/config"
	"github.com/Adarsh619/infinity-void/internal/limiter"
	"github.com/Adarsh619/infinity-void/internal/limiter/local"
)

// upstream returns a test server that echoes "<name> <path>" and counts hits.
func upstream(t *testing.T, name string) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, name+" "+r.URL.Path)
	}))
	t.Cleanup(s.Close)
	return s, &hits
}

func cfgRoute(prefix, upstreamURL, key, policyName string, burst int64) config.Route {
	return config.Route{
		PathPrefix: prefix, Upstream: upstreamURL, Key: key,
		Policy: limiter.Policy{Name: policyName, Rate: 1, Period: time.Hour, Burst: burst, FailOpen: true},
	}
}

func gateway(t *testing.T, l limiter.Limiter, routes ...config.Route) http.Handler {
	t.Helper()
	h, err := New(&config.Config{Routes: routes}, l)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func do(h http.Handler, path string, hdr ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.RemoteAddr = "203.0.113.9:1234"
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

func TestRoutesToUpstream(t *testing.T) {
	a, _ := upstream(t, "A")
	h := gateway(t, local.New(nil), cfgRoute("/api", a.URL, "ip", "p", 100))

	rec := do(h, "/api/users")
	if rec.Code != http.StatusOK || rec.Body.String() != "A /api/users" {
		t.Fatalf("got %d %q, want 200 \"A /api/users\"", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-RateLimit-Limit") != "100" || rec.Header().Get("X-RateLimit-Remaining") != "99" {
		t.Fatalf("rate-limit headers = %v", rec.Header())
	}
	if rec := do(h, "/other"); rec.Code != http.StatusNotFound {
		t.Fatalf("/other: status %d, want 404", rec.Code)
	}
}

func TestPrefixBoundary(t *testing.T) {
	a, _ := upstream(t, "A")
	h := gateway(t, local.New(nil), cfgRoute("/api", a.URL, "ip", "p", 100))
	if rec := do(h, "/apix"); rec.Code != http.StatusNotFound {
		t.Fatalf("/apix: status %d, want 404", rec.Code)
	}
	for _, p := range []string{"/api", "/api/"} {
		if rec := do(h, p); rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d, want 200", p, rec.Code)
		}
	}
}

func TestRootPrefixMatchesEverything(t *testing.T) {
	a, _ := upstream(t, "A")
	h := gateway(t, local.New(nil), cfgRoute("/", a.URL, "ip", "p", 100))
	if rec := do(h, "/anything/here"); rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200", rec.Code)
	}
}

func TestLongestPrefixWins(t *testing.T) {
	a, _ := upstream(t, "A")
	admin, _ := upstream(t, "ADMIN")
	h := gateway(t, local.New(nil),
		cfgRoute("/api", a.URL, "ip", "p", 100),
		cfgRoute("/api/admin", admin.URL, "ip", "q", 100))
	if rec := do(h, "/api/admin/x"); rec.Body.String() != "ADMIN /api/admin/x" {
		t.Fatalf("got %q, want the admin upstream", rec.Body.String())
	}
	if rec := do(h, "/api/x"); rec.Body.String() != "A /api/x" {
		t.Fatalf("got %q, want upstream A", rec.Body.String())
	}
}

func TestRateLimited(t *testing.T) {
	a, hits := upstream(t, "A")
	h := gateway(t, local.New(nil), cfgRoute("/api", a.URL, "ip", "p", 2))
	for i := range 2 {
		if rec := do(h, "/api"); rec.Code != http.StatusOK {
			t.Fatalf("request %d: status %d, want 200", i+1, rec.Code)
		}
	}
	rec := do(h, "/api")
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("3rd: status %d Retry-After %q, want 429 with Retry-After", rec.Code, rec.Header().Get("Retry-After"))
	}
	if hits.Load() != 2 {
		t.Fatalf("upstream hits = %d, want 2", hits.Load())
	}
}

func TestHeaderKey(t *testing.T) {
	a, _ := upstream(t, "A")
	h := gateway(t, local.New(nil), cfgRoute("/api", a.URL, "header:X-API-Key", "p", 1))

	if rec := do(h, "/api", "X-API-Key", "k1"); rec.Code != http.StatusOK {
		t.Fatalf("k1 first: %d", rec.Code)
	}
	if rec := do(h, "/api", "X-API-Key", "k1"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("k1 second: %d, want 429", rec.Code)
	}
	if rec := do(h, "/api", "X-API-Key", "k2"); rec.Code != http.StatusOK {
		t.Fatalf("k2: %d, want its own bucket", rec.Code)
	}
	rec := do(h, "/api")
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), `"missing_api_key"`) {
		t.Fatalf("missing key: %d %q, want 401 missing_api_key", rec.Code, rec.Body.String())
	}
}

type failingLimiter struct{}

func (failingLimiter) Allow(context.Context, string, limiter.Policy, int64) (limiter.Decision, error) {
	return limiter.Decision{}, errors.New("store down")
}

func TestLimiterErrorFailsOpenViaTiered(t *testing.T) {
	a, _ := upstream(t, "A")
	tiered := &limiter.Tiered{Local: local.New(nil), Global: failingLimiter{}}
	h := gateway(t, tiered, cfgRoute("/api", a.URL, "ip", "p", 10))
	if rec := do(h, "/api"); rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 (fail-open)", rec.Code)
	}
}

func TestLimiterErrorReturns503(t *testing.T) {
	a, hits := upstream(t, "A")
	h := gateway(t, failingLimiter{}, cfgRoute("/api", a.URL, "ip", "p", 10))
	rec := do(h, "/api")
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"limiter_unavailable"`) {
		t.Fatalf("got %d %q, want 503 limiter_unavailable", rec.Code, rec.Body.String())
	}
	if hits.Load() != 0 {
		t.Fatal("upstream reached despite limiter error")
	}
}

// The upstream must see the real client IP in X-Forwarded-For, not a spoofed chain.
func TestForwardedForNotSpoofable(t *testing.T) {
	var gotXFF atomic.Value
	s := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		gotXFF.Store(r.Header.Get("X-Forwarded-For"))
	}))
	t.Cleanup(s.Close)
	h := gateway(t, local.New(nil), cfgRoute("/api", s.URL, "ip", "p", 10))
	do(h, "/api", "X-Forwarded-For", "6.6.6.6")
	if got := gotXFF.Load(); got != "203.0.113.9" {
		t.Fatalf("upstream X-Forwarded-For = %q, want 203.0.113.9", got)
	}
}

// Dot segments and empty segments could match a lenient prefix and then be
// normalised by the upstream into a stricter route (or outside the prefix).
func TestNonCanonicalPathRejected(t *testing.T) {
	a, hits := upstream(t, "A")
	admin, adminHits := upstream(t, "ADMIN")
	h := gateway(t, local.New(nil),
		cfgRoute("/api", a.URL, "ip", "p", 100),
		cfgRoute("/api/admin", admin.URL, "ip", "q", 100))
	for _, p := range []string{"/api/x/../admin/delete", "/api//admin/delete", "/api/%2e%2e/internal", "/api/./x"} {
		if rec := do(h, p); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"bad_path"`) {
			t.Errorf("%s: got %d %q, want 400 bad_path", p, rec.Code, rec.Body.String())
		}
	}
	if hits.Load()+adminHits.Load() != 0 {
		t.Fatal("non-canonical path reached an upstream")
	}
	if rec := do(h, "/api/x/"); rec.Code != http.StatusOK {
		t.Fatalf("trailing slash: %d, want 200", rec.Code)
	}
}

// A huge header value would become a huge Valkey key.
func TestHeaderKeyTooLong(t *testing.T) {
	a, hits := upstream(t, "A")
	h := gateway(t, local.New(nil), cfgRoute("/api", a.URL, "header:X-API-Key", "p", 10))
	rec := do(h, "/api", "X-API-Key", strings.Repeat("k", 257))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"api_key_too_long"`) {
		t.Fatalf("got %d %q, want 400 api_key_too_long", rec.Code, rec.Body.String())
	}
	if hits.Load() != 0 {
		t.Fatal("oversized key reached the upstream")
	}
	if rec := do(h, "/api", "X-API-Key", strings.Repeat("k", 256)); rec.Code != http.StatusOK {
		t.Fatalf("256-byte key: %d, want 200", rec.Code)
	}
}

// Bodies are capped: a declared oversize body is rejected before proxying,
// and an undeclared (chunked) one is cut off at the cap.
func TestBodyTooLarge(t *testing.T) {
	a, hits := upstream(t, "A")
	h := gateway(t, local.New(nil), cfgRoute("/api", a.URL, "ip", "p", 10))
	r := httptest.NewRequest(http.MethodPost, "/api", strings.NewReader("x"))
	r.RemoteAddr = "203.0.113.9:1234"
	r.ContentLength = maxBodyBytes + 1
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), `"body_too_large"`) {
		t.Fatalf("got %d %q, want 413 body_too_large", rec.Code, rec.Body.String())
	}
	if hits.Load() != 0 {
		t.Fatal("oversized body reached the upstream")
	}
}

func TestChunkedBodyCapped(t *testing.T) {
	var got atomic.Int64
	s := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		got.Store(n)
	}))
	t.Cleanup(s.Close)
	h := gateway(t, local.New(nil), cfgRoute("/api", s.URL, "ip", "p", 10))
	r := httptest.NewRequest(http.MethodPost, "/api", io.LimitReader(zeros{}, maxBodyBytes+1024))
	r.RemoteAddr = "203.0.113.9:1234"
	r.ContentLength = -1 // unknown length, like a chunked upload
	h.ServeHTTP(httptest.NewRecorder(), r)
	if got.Load() > maxBodyBytes {
		t.Fatalf("upstream received %d bytes, want <= %d", got.Load(), maxBodyBytes)
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestNewRejectsBadConfig(t *testing.T) {
	if _, err := New(&config.Config{Routes: []config.Route{cfgRoute("/api", "::bad", "ip", "p", 1)}}, local.New(nil)); err == nil {
		t.Fatal("bad upstream: want error")
	}
	if _, err := New(&config.Config{TrustedProxies: []string{"nope"}}, local.New(nil)); err == nil {
		t.Fatal("bad trusted proxy: want error")
	}
}

// api_key/tenant routes need the auth wiring of Phase 2a Task 4; until then
// New must refuse them instead of treating "api_key" as a header name.
func TestNewRejectsUnsupportedKeyKinds(t *testing.T) {
	for _, k := range []string{"api_key", "tenant"} {
		if _, err := New(&config.Config{Routes: []config.Route{cfgRoute("/api", "http://up:80", k, "p", 1)}}, local.New(nil)); err == nil {
			t.Errorf("key %q: New() = nil error, want error", k)
		}
	}
}
