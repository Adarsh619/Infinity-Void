package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Adarsh619/infinity-void/internal/config"
	"github.com/Adarsh619/infinity-void/internal/keyhash"
	"github.com/Adarsh619/infinity-void/internal/keystore"
	"github.com/Adarsh619/infinity-void/internal/limiter"
	"github.com/Adarsh619/infinity-void/internal/limiter/local"
)

var testHasher = func() *keyhash.Hasher {
	h, err := keyhash.New([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		panic(err)
	}
	return h
}()

// Plaintext test keys: k-a and k-b share tenant acme; k-r is revoked.
const (
	keyA = "key-a-plaintext"
	keyB = "key-b-plaintext"
	keyR = "key-r-plaintext"
)

func testKeys(t *testing.T) *keystore.Store {
	t.Helper()
	yml := "keys:\n" +
		"  - {id: k-a, tenant: acme, hash: " + testHasher.Sum(keyA) + "}\n" +
		"  - {id: k-b, tenant: acme, hash: " + testHasher.Sum(keyB) + "}\n" +
		"  - {id: k-r, tenant: acme, hash: " + testHasher.Sum(keyR) + ", revoked: true}\n"
	p := filepath.Join(t.TempDir(), "keys.yaml")
	if err := os.WriteFile(p, []byte(yml), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := keystore.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func authGateway(t *testing.T, cfg *config.Config, l limiter.Limiter, o Options) http.Handler {
	t.Helper()
	if o.Hasher == nil {
		o.Hasher = testHasher
	}
	h, err := New(cfg, l, o)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// spyLimiter allows everything and records the keys it was asked about.
type spyLimiter struct {
	mu   sync.Mutex
	keys []string
}

func (s *spyLimiter) Allow(_ context.Context, key string, p limiter.Policy, _ int64) (limiter.Decision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keys = append(s.keys, key)
	return limiter.Decision{Allowed: true, Limit: p.Burst, Remaining: p.Burst - 1}, nil
}

func (s *spyLimiter) last() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.keys) == 0 {
		return ""
	}
	return s.keys[len(s.keys)-1]
}

func doReq(h http.Handler, path string, hdr http.Header) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.RemoteAddr = "203.0.113.9:1234"
	for k, vs := range hdr {
		r.Header[k] = vs
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

func apiKey(v ...string) http.Header { return http.Header{"X-Api-Key": v} }

func keyedGateway(t *testing.T, key string, burst int64) (http.Handler, *atomic.Int64) {
	t.Helper()
	a, hits := upstream(t, "A")
	cfg := &config.Config{Routes: []config.Route{cfgRoute("/api", a.URL, key, "p", burst)}}
	return authGateway(t, cfg, local.New(nil), Options{Keys: testKeys(t)}), hits
}

func wantError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if rec.Code != status || !strings.Contains(rec.Body.String(), `"`+code+`"`) {
		t.Fatalf("got %d %q, want %d %s", rec.Code, rec.Body.String(), status, code)
	}
}

func TestAPIKeyValid(t *testing.T) {
	h, hits := keyedGateway(t, "api_key", 10)
	if rec := doReq(h, "/api", apiKey(keyA)); rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200", rec.Code)
	}
	if hits.Load() != 1 {
		t.Fatalf("upstream hits %d, want 1", hits.Load())
	}
}

func TestAPIKeyUnknown(t *testing.T) {
	h, hits := keyedGateway(t, "api_key", 10)
	wantError(t, doReq(h, "/api", apiKey("nope")), http.StatusUnauthorized, "invalid_api_key")
	if hits.Load() != 0 {
		t.Fatal("unknown key reached the upstream")
	}
}

func TestAPIKeyRevoked(t *testing.T) {
	h, hits := keyedGateway(t, "api_key", 10)
	wantError(t, doReq(h, "/api", apiKey(keyR)), http.StatusUnauthorized, "invalid_api_key")
	if hits.Load() != 0 {
		t.Fatal("revoked key reached the upstream")
	}
}

func TestAPIKeyMissingAndEmpty(t *testing.T) {
	h, _ := keyedGateway(t, "api_key", 10)
	wantError(t, doReq(h, "/api", nil), http.StatusUnauthorized, "missing_api_key")
	wantError(t, doReq(h, "/api", apiKey("")), http.StatusUnauthorized, "missing_api_key")
}

func TestAPIKeyMultiple(t *testing.T) {
	h, hits := keyedGateway(t, "api_key", 10)
	wantError(t, doReq(h, "/api", apiKey(keyA, keyB)), http.StatusBadRequest, "multiple_api_keys")
	if hits.Load() != 0 {
		t.Fatal("ambiguous key reached the upstream")
	}
}

func TestAPIKeyTooLong(t *testing.T) {
	h, _ := keyedGateway(t, "api_key", 10)
	wantError(t, doReq(h, "/api", apiKey(strings.Repeat("k", 257))), http.StatusBadRequest, "api_key_too_long")
}

func TestTenantSharesBucket(t *testing.T) {
	h, _ := keyedGateway(t, "tenant", 1)
	if rec := doReq(h, "/api", apiKey(keyA)); rec.Code != http.StatusOK {
		t.Fatalf("key A: %d, want 200", rec.Code)
	}
	if rec := doReq(h, "/api", apiKey(keyB)); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("key B (same tenant): %d, want 429", rec.Code)
	}
}

func TestBucketKeysHashed(t *testing.T) {
	a, _ := upstream(t, "A")
	cases := []struct {
		key  string
		hdr  http.Header
		want string
	}{
		{"ip", nil, testHasher.Sum("203.0.113.9")},
		{"header:X-Client", http.Header{"X-Client": {"c1"}}, testHasher.Sum("c1")},
		{"api_key", apiKey(keyA), "k-a"},
		{"tenant", apiKey(keyA), "acme"},
	}
	for _, tc := range cases {
		spy := &spyLimiter{}
		cfg := &config.Config{Routes: []config.Route{cfgRoute("/api", a.URL, tc.key, "p", 10)}}
		h := authGateway(t, cfg, spy, Options{Keys: testKeys(t)})
		if rec := doReq(h, "/api", tc.hdr); rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d", tc.key, rec.Code)
		}
		if got := spy.last(); got != tc.want {
			t.Errorf("%s: limiter key %q, want %q", tc.key, got, tc.want)
		}
	}
}

// echoHeaders returns an upstream that records the request headers it saw.
func echoHeaders(t *testing.T) (*httptest.Server, *atomic.Value) {
	t.Helper()
	var seen atomic.Value
	s := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen.Store(r.Header.Clone())
	}))
	t.Cleanup(s.Close)
	return s, &seen
}

func TestIdentityHeadersToUpstream(t *testing.T) {
	s, seen := echoHeaders(t)
	cfg := &config.Config{Routes: []config.Route{cfgRoute("/api", s.URL, "api_key", "p", 10)}}
	h := authGateway(t, cfg, local.New(nil), Options{Keys: testKeys(t)})
	doReq(h, "/api", http.Header{"X-Api-Key": {keyA}, "X-Iv-Tenant": {"evil"}})
	got := seen.Load().(http.Header)
	if got.Get("X-IV-Key-Id") != "k-a" || got.Values("X-IV-Tenant")[0] != "acme" || len(got.Values("X-IV-Tenant")) != 1 {
		t.Fatalf("upstream identity headers = %v", got)
	}
}

func TestClientIdentityHeadersStripped(t *testing.T) {
	s, seen := echoHeaders(t)
	h := gateway(t, local.New(nil), cfgRoute("/api", s.URL, "ip", "p", 10))
	// X_IV_Tenant matters: CGI/WSGI/PHP/Rails map "_" and "-" to the same name.
	doReq(h, "/api", http.Header{"X-Iv-Tenant": {"evil"}, "X-Iv-Key-Id": {"evil"}, "X-Iv-Anything": {"x"}, "X_IV_Tenant": {"evil"}, "x_iv-key_id": {"evil"}})
	got := seen.Load().(http.Header)
	for k := range got {
		if strings.HasPrefix(strings.ReplaceAll(strings.ToLower(k), "_", "-"), "x-iv-") {
			t.Fatalf("client-sent %s reached the upstream: %v", k, got)
		}
	}
}

func preauthPolicy(burst int64) *limiter.Policy {
	return &limiter.Policy{Name: "preauth-ip", Rate: 1, Period: time.Hour, Burst: burst}
}

func TestPreauthLimitsBeforeAuth(t *testing.T) {
	a, _ := upstream(t, "A")
	cfg := &config.Config{Preauth: preauthPolicy(2), Routes: []config.Route{cfgRoute("/api", a.URL, "api_key", "p", 10)}}
	h := authGateway(t, cfg, local.New(nil), Options{Keys: testKeys(t), Preauth: local.New(nil)})
	wantError(t, doReq(h, "/api", apiKey("guess-1")), http.StatusUnauthorized, "invalid_api_key")
	wantError(t, doReq(h, "/api", apiKey("guess-2")), http.StatusUnauthorized, "invalid_api_key")
	wantError(t, doReq(h, "/api", apiKey("guess-3")), http.StatusTooManyRequests, "rate_limited")
}

func TestPreauthCountsUnmatchedPaths(t *testing.T) {
	a, _ := upstream(t, "A")
	cfg := &config.Config{Preauth: preauthPolicy(1), Routes: []config.Route{cfgRoute("/api", a.URL, "ip", "p", 10)}}
	h := authGateway(t, cfg, local.New(nil), Options{Preauth: local.New(nil)})
	wantError(t, doReq(h, "/nope", nil), http.StatusNotFound, "no_route")
	wantError(t, doReq(h, "/api", nil), http.StatusTooManyRequests, "rate_limited")
}

func TestNewRequiresDependencies(t *testing.T) {
	route := func(key string) *config.Config {
		return &config.Config{Routes: []config.Route{cfgRoute("/api", "http://up:80", key, "p", 1)}}
	}
	cases := map[string]struct {
		cfg *config.Config
		o   Options
	}{
		"nil hasher":              {route("ip"), Options{}},
		"api_key without keys":    {route("api_key"), Options{Hasher: testHasher}},
		"tenant without keys":     {route("tenant"), Options{Hasher: testHasher}},
		"preauth without limiter": {&config.Config{Preauth: preauthPolicy(1), Routes: route("ip").Routes}, Options{Hasher: testHasher}},
	}
	for name, tc := range cases {
		if _, err := New(tc.cfg, local.New(nil), tc.o); err == nil {
			t.Errorf("%s: New() = nil error, want error", name)
		}
	}
}

// The preauth 429 names the preauth policy, not a route's.
func TestPreauthTooManyIETF(t *testing.T) {
	a, _ := upstream(t, "A")
	cfg := &config.Config{RateLimitHeaders: "ietf", Preauth: preauthPolicy(1), Routes: []config.Route{cfgRoute("/api", a.URL, "ip", "p", 10)}}
	h := authGateway(t, cfg, local.New(nil), Options{Preauth: local.New(nil)})
	doReq(h, "/api", nil)
	rec := doReq(h, "/api", nil)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("RateLimit-Policy") != `"preauth-ip";q=1;w=3600` {
		t.Fatalf("status=%d RateLimit-Policy=%q", rec.Code, rec.Header().Get("RateLimit-Policy"))
	}
}
