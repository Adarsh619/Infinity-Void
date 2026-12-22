package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const sample = "../../deploy/compose/gateway.yaml"

func TestLoadSample(t *testing.T) {
	c, err := Load(sample)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Routes) != 2 {
		t.Fatalf("routes = %d, want 2", len(c.Routes))
	}
	if c.Listen != ":8080" || c.ValkeyAddr != "valkey:6379" {
		t.Fatalf("listen=%q valkey=%q", c.Listen, c.ValkeyAddr)
	}
	if c.StoreTimeout != 5*time.Millisecond {
		t.Fatalf("StoreTimeout = %v, want default 5ms", c.StoreTimeout)
	}
	r := c.Routes[0]
	if r.PathPrefix != "/api/echo" || r.Upstream != "http://echo:5678" || r.Key != "ip" {
		t.Fatalf("route 0 = %+v", r)
	}
	p := r.Policy
	if p.Name != "echo-per-ip" || p.Rate != 10 || p.Period != time.Second || p.Burst != 10 {
		t.Fatalf("policy 0 = %+v", p)
	}
	if !p.FailOpen || !c.Routes[1].Policy.FailOpen {
		t.Fatal("FailOpen should default to true")
	}
	if c.Routes[1].Key != "api_key" || c.Routes[1].Policy.Period != time.Minute {
		t.Fatalf("route 1 = %+v", c.Routes[1])
	}
	if c.KeysFile != filepath.Join("..", "..", "deploy", "compose", "keys.yaml") {
		t.Fatalf("KeysFile = %q, want it next to gateway.yaml", c.KeysFile)
	}
	if pa := c.Preauth; pa == nil || pa.Name != "preauth-ip" || pa.Rate != 50 || pa.Period != time.Second || pa.Burst != 100 {
		t.Fatalf("Preauth = %+v", pa)
	}
}

const validRoute = `
  - path_prefix: /api
    upstream: http://up:80
    key: ip
    policy: {name: p, rate: 1, period: 1s, burst: 1}
`

func TestLoadExplicitValues(t *testing.T) {
	c, err := Load(write(t, `
listen: ":9000"
valkey_addr: "v:6379"
store_timeout: 20ms
trusted_proxies: ["10.0.0.0/8"]
routes:
  - path_prefix: /api
    upstream: https://up.example
    key: ip
    policy: {name: p, rate: 1, period: 1s, burst: 1, fail_open: false}
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != ":9000" || c.StoreTimeout != 20*time.Millisecond || c.Routes[0].Policy.FailOpen {
		t.Fatalf("got %+v", c)
	}
	if len(c.TrustedProxies) != 1 || c.TrustedProxies[0] != "10.0.0.0/8" {
		t.Fatalf("TrustedProxies = %v", c.TrustedProxies)
	}
}

func TestLoadRejects(t *testing.T) {
	cases := map[string]string{
		"no routes":          "valkey_addr: v:6379\nroutes: []\n",
		"bad upstream":       "valkey_addr: v:6379\nroutes:\n" + strings.Replace(validRoute, "http://up:80", "::not a url", 1),
		"upstream no scheme": "valkey_addr: v:6379\nroutes:\n" + strings.Replace(validRoute, "http://up:80", "up:80", 1),
		"cookie key":         "valkey_addr: v:6379\nroutes:\n" + strings.Replace(validRoute, "key: ip", "key: cookie", 1),
		"empty header key":   "valkey_addr: v:6379\nroutes:\n" + strings.Replace(validRoute, "key: ip", `key: "header:"`, 1),
		"proxy not CIDR":     "valkey_addr: v:6379\ntrusted_proxies: [nope]\nroutes:\n" + validRoute,
		"duplicate prefix": "valkey_addr: v:6379\nroutes:\n" + validRoute +
			strings.Replace(validRoute, "name: p,", "name: q,", 1),
		"prefix without /": "valkey_addr: v:6379\nroutes:\n" + strings.Replace(validRoute, "path_prefix: /api", "path_prefix: api", 1),
		"invalid policy":   "valkey_addr: v:6379\nroutes:\n" + strings.Replace(validRoute, "rate: 1,", "rate: 0,", 1),
		"no valkey addr":   "routes:\n" + validRoute,
		"unknown field":    "valkey_addr: v:6379\nlisten_port: 80\nroutes:\n" + validRoute,
		"negative timeout": "valkey_addr: v:6379\nstore_timeout: -1ms\nroutes:\n" + validRoute,
		// Same policy name = same buckets: one route could drain another's limits.
		"duplicate policy name": "valkey_addr: v:6379\nroutes:\n" + validRoute +
			strings.Replace(validRoute, "path_prefix: /api", "path_prefix: /other", 1),
	}
	for name, yml := range cases {
		if _, err := Load(write(t, yml)); err == nil {
			t.Errorf("%s: Load() = nil error, want error", name)
		}
	}
}

func TestLoadMissingFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "nope.yaml")); err == nil {
		t.Fatal("missing file: want error")
	}
}

func write(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "gateway.yaml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const authRoutes = `
valkey_addr: v:6379
api_keys_file: /etc/infinity-void/keys.yaml
preauth: {name: preauth-ip, rate: 50, period: 1s, burst: 100}
routes:
  - path_prefix: /partner
    upstream: http://up:80
    key: api_key
    policy: {name: per-key, rate: 1, period: 1s, burst: 1}
  - path_prefix: /tenant
    upstream: http://up:80
    key: tenant
    policy: {name: per-tenant, rate: 1, period: 1s, burst: 1}
`

func TestLoadAuthKinds(t *testing.T) {
	c, err := Load(write(t, authRoutes))
	if err != nil {
		t.Fatal(err)
	}
	if c.KeysFile != "/etc/infinity-void/keys.yaml" {
		t.Fatalf("KeysFile = %q", c.KeysFile)
	}
	if c.Routes[0].Key != "api_key" || c.Routes[1].Key != "tenant" {
		t.Fatalf("keys = %q, %q", c.Routes[0].Key, c.Routes[1].Key)
	}
	p := c.Preauth
	if p == nil || p.Name != "preauth-ip" || p.Rate != 50 || p.Period != time.Second || p.Burst != 100 {
		t.Fatalf("Preauth = %+v", p)
	}
}

func TestLoadPreauthOptional(t *testing.T) {
	c, err := Load(write(t, "valkey_addr: v:6379\nroutes:\n"+validRoute))
	if err != nil {
		t.Fatal(err)
	}
	if c.Preauth != nil || c.KeysFile != "" {
		t.Fatalf("Preauth=%+v KeysFile=%q, want unset", c.Preauth, c.KeysFile)
	}
}

func TestLoadRejectsAuthConfig(t *testing.T) {
	cases := map[string]string{
		"api_key without key file": strings.Replace(authRoutes, "api_keys_file: /etc/infinity-void/keys.yaml\n", "", 1),
		"preauth rate 0":           strings.Replace(authRoutes, "rate: 50,", "rate: 0,", 1),
		"preauth name clashes":     strings.Replace(authRoutes, "name: preauth-ip", "name: per-key", 1),
		"preauth unknown field":    strings.Replace(authRoutes, "burst: 100}", "burst: 100, scope: global}", 1),
	}
	for name, yml := range cases {
		if _, err := Load(write(t, yml)); err == nil {
			t.Errorf("%s: Load() = nil error, want error", name)
		}
	}
}

func TestLoadAccessLog(t *testing.T) {
	c, err := Load(sample)
	if err != nil {
		t.Fatal(err)
	}
	if !c.AccessLog {
		t.Fatal("AccessLog should default to true")
	}
	c, err = Load(write(t, "valkey_addr: v:6379\naccess_log: false\nroutes:\n"+validRoute))
	if err != nil {
		t.Fatal(err)
	}
	if c.AccessLog {
		t.Fatal("access_log: false should load as false")
	}
}

func TestLoadMetricsListen(t *testing.T) {
	c, err := Load(sample)
	if err != nil {
		t.Fatal(err)
	}
	if c.MetricsListen != ":9090" {
		t.Fatalf("MetricsListen = %q, want :9090", c.MetricsListen)
	}
	c, err = Load(write(t, "valkey_addr: v:6379\nroutes:\n"+validRoute))
	if err != nil || c.MetricsListen != "" {
		t.Fatalf("default MetricsListen = %q err=%v, want off", c.MetricsListen, err)
	}
	// Metrics must never share the public port.
	if _, err := Load(write(t, "valkey_addr: v:6379\nlisten: \":8080\"\nmetrics_listen: \":8080\"\nroutes:\n"+validRoute)); err == nil {
		t.Fatal("metrics_listen == listen: want error")
	}
}

func TestLoadRejectsStrict(t *testing.T) {
	base := "valkey_addr: v:6379\nroutes:\n"
	cases := map[string]string{
		"second YAML document": base + validRoute + "---\nlisten: \":1\"\n",
		"store_timeout 0":      "store_timeout: 0s\n" + base + validRoute,
		"prefix //api":         base + strings.Replace(validRoute, "path_prefix: /api", "path_prefix: //api", 1),
		"prefix with ..":       base + strings.Replace(validRoute, "path_prefix: /api", "path_prefix: /api/../x", 1),
		"prefix with .":        base + strings.Replace(validRoute, "path_prefix: /api", "path_prefix: /api/./x", 1),
		"upstream no hostname": base + strings.Replace(validRoute, "http://up:80", "http://:80", 1),
		"upstream userinfo":    base + strings.Replace(validRoute, "http://up:80", "http://u:p@up", 1),
		"upstream query":       base + strings.Replace(validRoute, "http://up:80", "http://up/?q=1", 1),
		"upstream fragment":    base + strings.Replace(validRoute, "http://up:80", "http://up/#f", 1),
		"header name space":    base + strings.Replace(validRoute, "key: ip", `key: "header:X Key"`, 1),
		"header leading space": base + strings.Replace(validRoute, "key: ip", `key: "header: X-Key"`, 1),
		"metrics same port":    "listen: \":8080\"\nmetrics_listen: \"0.0.0.0:8080\"\n" + base + validRoute,
		"listen not host:port": "listen: \"8080\"\n" + base + validRoute,
		"metrics_listen bad":   "metrics_listen: \"9090\"\n" + base + validRoute,
		"/api and /api/": base + validRoute +
			strings.Replace(strings.Replace(validRoute, "path_prefix: /api", "path_prefix: /api/", 1), "name: p,", "name: q,", 1),
	}
	for name, yml := range cases {
		if _, err := Load(write(t, yml)); err == nil {
			t.Errorf("%s: Load() = nil error, want error", name)
		}
	}
}

func TestPrefixNormalised(t *testing.T) {
	c, err := Load(write(t, "valkey_addr: v:6379\nroutes:\n"+strings.Replace(validRoute, "path_prefix: /api", "path_prefix: /api/", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if c.Routes[0].PathPrefix != "/api" {
		t.Fatalf("PathPrefix = %q, want /api", c.Routes[0].PathPrefix)
	}
	c, err = Load(write(t, "valkey_addr: v:6379\nroutes:\n"+strings.Replace(validRoute, "path_prefix: /api", "path_prefix: /", 1)))
	if err != nil || c.Routes[0].PathPrefix != "/" {
		t.Fatalf("root prefix: %v %v", c, err)
	}
}

func TestLoadAcceptsDistinctListeners(t *testing.T) {
	for _, m := range []string{"127.0.0.1:9090", ":9090", "[::1]:9091"} {
		if _, err := Load(write(t, "listen: \":8080\"\nmetrics_listen: \""+m+"\"\nvalkey_addr: v:6379\nroutes:\n"+validRoute)); err != nil {
			t.Errorf("metrics_listen %q: %v", m, err)
		}
	}
}

func TestLoadRateLimitHeaders(t *testing.T) {
	c, err := Load(sample)
	if err != nil {
		t.Fatal(err)
	}
	if c.RateLimitHeaders != "legacy" {
		t.Fatalf("RateLimitHeaders = %q, want legacy default", c.RateLimitHeaders)
	}
	c, err = Load(write(t, "valkey_addr: v:6379\nrate_limit_headers: ietf\nroutes:\n"+validRoute))
	if err != nil {
		t.Fatal(err)
	}
	if c.RateLimitHeaders != "ietf" {
		t.Fatalf("RateLimitHeaders = %q, want ietf", c.RateLimitHeaders)
	}
	if _, err := Load(write(t, "valkey_addr: v:6379\nrate_limit_headers: bogus\nroutes:\n"+validRoute)); err == nil || !strings.Contains(err.Error(), "rate_limit_headers") {
		t.Fatalf("bogus mode: err = %v", err)
	}
}

func TestLoadBenchConfig(t *testing.T) {
	c, err := Load("../../deploy/compose/gateway.bench.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if c.Preauth != nil || len(c.Routes) != 1 || c.Routes[0].Key != "header:X-Bench-Id" {
		t.Fatalf("bench config = %+v", c)
	}
}

func TestLoadShadow(t *testing.T) {
	c, err := Load(write(t, "valkey_addr: v:6379\npreauth: {name: pre, rate: 1, period: 1s, burst: 1, shadow: true}\nroutes:\n"+validRoute))
	if err != nil {
		t.Fatal(err)
	}
	if !c.Preauth.Shadow || c.Routes[0].Policy.Shadow {
		t.Fatalf("preauth shadow=%v route shadow=%v, want true/false (default)", c.Preauth.Shadow, c.Routes[0].Policy.Shadow)
	}
	c, err = Load(write(t, "valkey_addr: v:6379\nroutes:\n"+strings.Replace(validRoute, "burst: 1}", "burst: 1, shadow: true}", 1)))
	if err != nil || !c.Routes[0].Policy.Shadow {
		t.Fatalf("route shadow: %v, err %v", c, err)
	}
}

func TestRejectsReservedPrefix(t *testing.T) {
	_, err := Load(write(t, "valkey_addr: v:6379\nroutes:\n"+strings.Replace(validRoute, "name: p,", "name: rls.x,", 1)))
	if err == nil || !strings.Contains(err.Error(), "rls.") {
		t.Fatalf("err = %v, want reserved rls. prefix rejected", err)
	}
}

// These errors are logged, so they must not repeat a password from the file.
func TestLoadErrorsOmitCredentials(t *testing.T) {
	const secret = "hunter2"
	for _, addr := range []string{"redis://:hunter2@v:6379", "bob:hunter2@v:6379", "hunter2@v:6379"} {
		_, err := Load(write(t, "valkey_addr: '"+addr+"'\nroutes:\n"+validRoute))
		if err == nil || strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), "valkey_addr") {
			t.Errorf("valkey_addr: err = %v", err)
		}
	}
	for _, up := range []string{"http://bob:hunter2@up:80", "http://up:80/?token=hunter2", "http://bob:hunter2@up:bad"} {
		_, err := Load(write(t, "valkey_addr: v:6379\nroutes:\n"+strings.Replace(validRoute, "http://up:80", "'"+up+"'", 1)))
		if err == nil || strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), "routes[0] (/api): upstream") {
			t.Errorf("upstream: err = %v", err)
		}
	}
}

func TestParseMatchesLoad(t *testing.T) {
	raw, err := os.ReadFile(sample)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	parsed.KeysFile = filepath.Join(filepath.Dir(sample), parsed.KeysFile) // only Load knows where the file is
	loaded, err := Load(sample)
	if err != nil || !reflect.DeepEqual(parsed, loaded) {
		t.Fatalf("Parse = %+v, Load = %+v, %v", parsed, loaded, err)
	}
	if _, err := Parse(nil); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Errorf("empty document: %v", err)
	}
}

// A relative key file is looked up next to gateway.yaml, so that the same
// document works from any working directory and in the control plane.
func TestLoadRelativeKeysFile(t *testing.T) {
	for in, want := range map[string]func(dir string) string{
		"keys.yaml":                    func(dir string) string { return filepath.Join(dir, "keys.yaml") },
		"sub/keys.yaml":                func(dir string) string { return filepath.Join(dir, "sub", "keys.yaml") },
		"/etc/infinity-void/keys.yaml": func(string) string { return "/etc/infinity-void/keys.yaml" },
	} {
		p := write(t, "valkey_addr: v:6379\napi_keys_file: "+in+"\nroutes:"+validRoute)
		c, err := Load(p)
		if err != nil {
			t.Fatal(err)
		}
		if w := want(filepath.Dir(p)); c.KeysFile != w {
			t.Errorf("%s: KeysFile = %q, want %q", in, c.KeysFile, w)
		}
	}
	c, err := Load(write(t, "valkey_addr: v:6379\nroutes:"+validRoute))
	if err != nil || c.KeysFile != "" {
		t.Errorf("no key file: %q, %v", c.KeysFile, err)
	}
}
