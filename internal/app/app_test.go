package app

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/Adarsh619/infinity-void/internal/config"
	"github.com/Adarsh619/infinity-void/internal/keyhash"
	"github.com/Adarsh619/infinity-void/internal/keystore"
	"github.com/Adarsh619/infinity-void/internal/limiter/local"
	"github.com/Adarsh619/infinity-void/internal/obs"
)

var hasher = func() *keyhash.Hasher {
	h, err := keyhash.New([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		panic(err)
	}
	return h
}()

type env struct {
	dir      string
	upstream string
	reader   *sdkmetric.ManualReader
	app      *App
}

// route renders one routes[] entry for gateway.yaml.
func route(prefix, upstream, key, policy string, burst int) string {
	return fmt.Sprintf("  - path_prefix: %s\n    upstream: %s\n    key: %s\n    policy: {name: %s, rate: 1, period: 1h, burst: %d}\n",
		prefix, upstream, key, policy, burst)
}

func keysYAML(entries ...string) string {
	out := "keys:\n"
	for _, k := range entries {
		out += "  - {id: " + k + ", tenant: t, hash: " + hasher.Sum("plain-"+k) + "}\n"
	}
	return out
}

func (e *env) writeConfig(t *testing.T, head string, routes ...string) {
	t.Helper()
	body := "valkey_addr: v:6379\napi_keys_file: " + filepath.ToSlash(filepath.Join(e.dir, "keys.yaml")) + "\n" + head + "routes:\n" + strings.Join(routes, "")
	write(t, filepath.Join(e.dir, "gateway.yaml"), body)
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func newEnv(t *testing.T, routes ...string) *env {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
	t.Cleanup(up.Close)
	e := &env{dir: t.TempDir(), upstream: up.URL, reader: sdkmetric.NewManualReader()}
	write(t, filepath.Join(e.dir, "keys.yaml"), keysYAML("k1"))
	if len(routes) == 0 {
		routes = []string{route("/a", up.URL, "ip", "pa", 100)}
	}
	e.writeConfig(t, "", routes...)
	m, err := obs.NewMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(e.reader)))
	if err != nil {
		t.Fatal(err)
	}
	e.app, err = New(filepath.Join(e.dir, "gateway.yaml"), Deps{
		Limiter: local.New(nil), Preauth: local.New(nil), Hasher: hasher, Metrics: m,
	})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) get(path string, key ...string) int {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.RemoteAddr = "203.0.113.9:1234"
	if len(key) > 0 {
		r.Header.Set("X-API-Key", key[0])
	}
	rec := httptest.NewRecorder()
	e.app.ServeHTTP(rec, r)
	return rec.Code
}

func (e *env) reloads(t *testing.T, result string) int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := e.reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "iv_config_reloads_total" {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				if v, _ := dp.Attributes.Value("result"); v.AsString() == result {
					return dp.Value
				}
			}
		}
	}
	return 0
}

func TestNewFailsOnBadConfig(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "gateway.yaml"), "routes: [")
	if _, err := New(filepath.Join(dir, "gateway.yaml"), Deps{Limiter: local.New(nil), Hasher: hasher}); err == nil {
		t.Fatal("bad config: want error")
	}
}

func TestReloadSwapsRoutes(t *testing.T) {
	e := newEnv(t)
	if c := e.get("/b"); c != http.StatusNotFound {
		t.Fatalf("/b before reload: %d, want 404", c)
	}
	e.writeConfig(t, "", route("/a", e.upstream, "ip", "pa", 100), route("/b", e.upstream, "ip", "pb", 100))
	if _, err := e.app.Reload(); err != nil {
		t.Fatal(err)
	}
	if c := e.get("/b"); c != http.StatusOK {
		t.Fatalf("/b after reload: %d, want 200", c)
	}
	if n := e.reloads(t, "success"); n != 1 {
		t.Fatalf("reloads success = %d, want 1", n)
	}
}

func TestReloadBadConfigKeepsOld(t *testing.T) {
	e := newEnv(t)
	write(t, filepath.Join(e.dir, "gateway.yaml"), "routes: [")
	if _, err := e.app.Reload(); err == nil {
		t.Fatal("bad config: Reload() = nil error")
	}
	if c := e.get("/a"); c != http.StatusOK {
		t.Fatalf("/a after failed reload: %d, want 200 (old config)", c)
	}
	if n := e.reloads(t, "failure"); n != 1 {
		t.Fatalf("reloads failure = %d, want 1", n)
	}
}

func TestReloadBadKeysKeepsOld(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(t, "", route("/k", e.upstream, "api_key", "pk", 100))
	if _, err := e.app.Reload(); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(e.dir, "keys.yaml"), "keys:\n  - {id: k1, tenant: t, hash: "+strings.ToUpper(hasher.Sum("plain-k1"))+"}\n")
	if _, err := e.app.Reload(); err == nil {
		t.Fatal("bad keys: Reload() = nil error")
	}
	if c := e.get("/k", "plain-k1"); c != http.StatusOK {
		t.Fatalf("old key after failed reload: %d, want 200", c)
	}
}

func TestReloadNewKey(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(t, "", route("/k", e.upstream, "api_key", "pk", 100))
	if _, err := e.app.Reload(); err != nil {
		t.Fatal(err)
	}
	if c := e.get("/k", "plain-k2"); c != http.StatusUnauthorized {
		t.Fatalf("k2 before reload: %d, want 401", c)
	}
	write(t, filepath.Join(e.dir, "keys.yaml"), keysYAML("k1", "k2"))
	if _, err := e.app.Reload(); err != nil {
		t.Fatal(err)
	}
	if c := e.get("/k", "plain-k2"); c != http.StatusOK {
		t.Fatalf("k2 after reload: %d, want 200", c)
	}
}

func TestReloadKeepsBucketState(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(t, "", route("/a", e.upstream, "ip", "pa", 1))
	if _, err := e.app.Reload(); err != nil {
		t.Fatal(err)
	}
	if c := e.get("/a"); c != http.StatusOK {
		t.Fatalf("first: %d", c)
	}
	if c := e.get("/a"); c != http.StatusTooManyRequests {
		t.Fatalf("second: %d, want 429", c)
	}
	if _, err := e.app.Reload(); err != nil {
		t.Fatal(err)
	}
	if c := e.get("/a"); c != http.StatusTooManyRequests {
		t.Fatalf("after identical reload: %d, want 429 (bucket kept)", c)
	}
}

func TestReloadRestartRequired(t *testing.T) {
	e := newEnv(t)
	before := e.app.Config()
	e.writeConfig(t, "listen: \":9999\"\n", route("/a", e.upstream, "ip", "pa", 100), route("/b", e.upstream, "ip", "pb", 100))
	body, _ := os.ReadFile(filepath.Join(e.dir, "gateway.yaml"))
	write(t, filepath.Join(e.dir, "gateway.yaml"), strings.Replace(string(body), "valkey_addr: v:6379", "valkey_addr: other:6379", 1))

	restart, err := e.app.Reload()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(restart, ",") != "listen,valkey_addr" {
		t.Fatalf("restartRequired = %v, want [listen valkey_addr]", restart)
	}
	if c := e.get("/b"); c != http.StatusOK {
		t.Fatalf("/b: %d, want routes applied despite restart-required fields", c)
	}
	if got := e.app.Config(); got.Listen != before.Listen || got.ValkeyAddr != before.ValkeyAddr {
		t.Fatalf("Config() = listen %q valkey %q, want running values %q %q", got.Listen, got.ValkeyAddr, before.Listen, before.ValkeyAddr)
	}
}

// Requests must never see a half-applied config while reloads run.
func TestHandlerSwapRace(t *testing.T) {
	e := newEnv(t)
	// Huge burst: this test is about swaps, not limits (429 would be correct, not a race).
	e.writeConfig(t, "", route("/a", e.upstream, "ip", "pa", 1_000_000))
	if _, err := e.app.Reload(); err != nil {
		t.Fatal(err)
	}
	stop := time.Now().Add(200 * time.Millisecond)
	var wg sync.WaitGroup
	bad := make(chan int, 1)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(stop) {
				if c := e.get("/a"); c != http.StatusOK { // /a exists in every config: 404 = half-built table
					select {
					case bad <- c:
					default:
					}
				}
			}
		}()
	}
	for time.Now().Before(stop) {
		if _, err := e.app.Reload(); err != nil {
			t.Fatal(err)
		}
	}
	wg.Wait()
	select {
	case c := <-bad:
		t.Fatalf("status %d during reloads", c)
	default:
	}
}

func TestConcurrentReloads(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(t, "", route("/a", e.upstream, "ip", "pa", 100), route("/b", e.upstream, "ip", "pb", 100))
	var wg sync.WaitGroup
	errs := make(chan error, 10)
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := e.app.Reload(); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if n := len(e.app.Config().Routes); n != 2 {
		t.Fatalf("routes = %d, want 2 (file on disk)", n)
	}
	if n := e.reloads(t, "success"); n != 10 {
		t.Fatalf("reloads success = %d, want 10", n)
	}
}

func TestReloadMetricsListenNeedsRestart(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(t, "metrics_listen: \":9191\"\n", route("/a", e.upstream, "ip", "pa", 100))
	restart, err := e.app.Reload()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(restart, ",") != "metrics_listen" || e.app.Config().MetricsListen != "" {
		t.Fatalf("restart=%v MetricsListen=%q, want [metrics_listen] and the running value kept", restart, e.app.Config().MetricsListen)
	}
}

// rate_limit_headers is reloadable: the new mode applies with no restart needed.
func TestReloadRateLimitHeaders(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(t, "rate_limit_headers: ietf\n", route("/a", e.upstream, "ip", "pa", 100))
	restart, err := e.app.Reload()
	if err != nil || len(restart) != 0 {
		t.Fatalf("restart=%v err=%v, want none", restart, err)
	}
	r := httptest.NewRequest(http.MethodGet, "/a", nil)
	r.RemoteAddr = "203.0.113.9:1234"
	rec := httptest.NewRecorder()
	e.app.ServeHTTP(rec, r)
	if rec.Header().Get("RateLimit") == "" || rec.Header().Get("X-RateLimit-Limit") != "" {
		t.Fatalf("headers after reload = %v, want IETF only", rec.Header())
	}
}

// Apply is Reload for a config that didn't come from files (Phase 4b).
func TestApply(t *testing.T) {
	e := newEnv(t)
	parse := func(head string, routes ...string) *config.Config {
		t.Helper()
		c, err := config.Parse([]byte("valkey_addr: v:6379\napi_keys_file: keys.yaml\n" + head + "routes:\n" + strings.Join(routes, "")))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	keys := func(ids ...string) *keystore.Store {
		t.Helper()
		m := map[string]keystore.Key{}
		for _, id := range ids {
			m[hasher.Sum("plain-"+id)] = keystore.Key{ID: id, Tenant: "t"}
		}
		s, err := keystore.FromHashes(m)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	a := func(burst int) string { return route("/a", e.upstream, "ip", "pa", burst) }
	k := route("/k", e.upstream, "api_key", "pk", 100)

	restart, err := e.app.Apply(parse("listen: ':9999'\n", a(1), k), keys("k2"))
	if err != nil || strings.Join(restart, ",") != "listen" {
		t.Fatalf("restart %v, err %v; want listen", restart, err)
	}
	if e.app.Config().Listen == ":9999" {
		t.Error("Config() shows a listen address that isn't running")
	}
	if c := e.get("/k", "plain-k2"); c != 200 {
		t.Errorf("new key: %d", c)
	}
	if c := e.get("/k", "plain-k1"); c != 401 {
		t.Errorf("key from the old file: %d, want 401", c)
	}
	if first, second := e.get("/a"), e.get("/a"); first != 200 || second != 429 {
		t.Errorf("burst 1: %d, %d", first, second)
	}
	if _, err := e.app.Apply(parse("", a(1), k), keys()); err != nil {
		t.Fatal(err)
	}
	if c := e.get("/a"); c != 429 {
		t.Errorf("after another Apply: %d, want 429: the bucket must survive", c)
	}
	if c := e.get("/k", "plain-k2"); c != 401 {
		t.Errorf("with no keys at all: %d, want 401", c)
	}
	if _, err := e.app.Apply(parse("", a(1), k), keys("k3")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.app.Apply(parse("", a(1), k), nil); err == nil {
		t.Error("a config that needs keys was applied without a key store")
	}
	if c := e.get("/k", "plain-k3"); c != 200 {
		t.Errorf("after a failed Apply: %d, want the old handler", c)
	}
	if ok, bad := e.reloads(t, "success"), e.reloads(t, "failure"); ok != 3 || bad != 1 {
		t.Errorf("reloads: %d good, %d bad; want 3 and 1", ok, bad)
	}
}
