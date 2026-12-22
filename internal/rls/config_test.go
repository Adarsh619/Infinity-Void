package rls

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Adarsh619/infinity-void/internal/limiter"
)

const example = "testdata/ratelimitd.yaml"

func write(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "ratelimitd.yaml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func mustLoad(t *testing.T, path string) *Config {
	t.Helper()
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// descriptors wraps a flow-style descriptor list in a minimal valid config.
func descriptors(list string) string {
	return "valkey_addr: v:6379\ndomains:\n  - {domain: d, descriptors: [" + list + "]}\n"
}

const limit = "rate_limit: {unit: second, requests_per_unit: 10}"

func TestLoadExample(t *testing.T) {
	c := mustLoad(t, example)
	if c.GRPCListen != ":8081" || c.MetricsListen != ":9091" || c.ValkeyAddr != "valkey:6379" || c.StoreTimeout != 5*time.Millisecond {
		t.Fatalf("process settings = %+v", c)
	}
	edge := c.Domains["edge"]
	if len(c.Domains) != 1 || len(edge) != 2 {
		t.Fatalf("domains = %v", c.Domains)
	}
	partner := edge[1]
	want := Limit{
		Policy:          limiter.Policy{Name: "rls.partner", Rate: 100, Period: time.Minute, Burst: 20},
		Unit:            "minute",
		RequestsPerUnit: 100,
	}
	if partner.Key != "generic_key" || partner.Value != "partner" || *partner.Limit != want {
		t.Fatalf("partner = %+v limit %+v, want %+v", partner, partner.Limit, want)
	}
	if len(partner.Children) != 1 || partner.Children[0].Key != "path" || !partner.Children[0].Limit.Policy.Shadow {
		t.Fatalf("nested path node = %+v, want shadow", partner.Children)
	}
}

func TestDefaults(t *testing.T) {
	c := mustLoad(t, write(t, descriptors("{key: k, "+limit+"}")))
	if c.GRPCListen != ":8081" || c.MetricsListen != "" || c.StoreTimeout != 5*time.Millisecond {
		t.Fatalf("defaults = %+v", c)
	}
	if p := c.Domains["d"][0].Limit.Policy; p.Burst != 10 || !p.FailOpen || p.Shadow {
		t.Fatalf("policy = %+v, want burst 10, fail open, not shadow", p)
	}
}

func TestStoreTimeout(t *testing.T) {
	c := mustLoad(t, write(t, "store_timeout: 20ms\n"+descriptors("{key: k, "+limit+"}")))
	if c.StoreTimeout != 20*time.Millisecond {
		t.Fatalf("StoreTimeout = %v, want 20ms", c.StoreTimeout)
	}
}

// A key-only node and the same key with a value are different descriptors.
func TestKeyOnlyBesideValue(t *testing.T) {
	c := mustLoad(t, write(t, descriptors("{key: k, "+limit+"}, {key: k, value: v, "+limit+"}")))
	if n := c.Domains["d"]; len(n) != 2 || n[0].Value != "" || n[1].Value != "v" {
		t.Fatalf("nodes = %+v", n)
	}
}

func TestExplicitNameCollision(t *testing.T) {
	const named = "rate_limit: {name: same, unit: second, requests_per_unit: 1}"
	_, err := Load(write(t, descriptors("{key: a, "+named+"}, {key: b, "+named+"}")))
	if err == nil || !strings.Contains(err.Error(), "d/a") || !strings.Contains(err.Error(), "d/b") {
		t.Fatalf("err = %v, want both paths named", err)
	}
}

func TestUnits(t *testing.T) {
	for unit, period := range map[string]time.Duration{
		"second": time.Second, "minute": time.Minute, "hour": time.Hour, "day": 24 * time.Hour,
	} {
		c := mustLoad(t, write(t, descriptors("{key: k, rate_limit: {unit: "+unit+", requests_per_unit: 10}}")))
		if l := c.Domains["d"][0].Limit; l.Policy.Period != period || l.Unit != unit {
			t.Errorf("%s: %+v", unit, l)
		}
	}
}

func TestGeneratedNamesPrefixed(t *testing.T) {
	edge := mustLoad(t, example).Domains["edge"]
	if got := edge[0].Limit.Policy.Name; got != "rls.edge.remote_address" {
		t.Errorf("name = %q", got)
	}
	// The parent's explicit name names only the parent.
	if got := edge[1].Children[0].Limit.Policy.Name; got != "rls.edge.generic_key_partner.path" {
		t.Errorf("nested name = %q", got)
	}
	c := mustLoad(t, write(t, descriptors("{key: path, value: '/v1:x', "+limit+"}")))
	if got := c.Domains["d"][0].Limit.Policy.Name; got != "rls.d.path__v1_x" {
		t.Errorf("sanitised name = %q", got)
	}
}

func TestUnlimited(t *testing.T) {
	c := mustLoad(t, write(t, descriptors("{key: k, rate_limit: {unlimited: true}}")))
	if l := c.Domains["d"][0].Limit; l == nil || *l != (Limit{Unlimited: true}) {
		t.Fatalf("limit = %+v", l)
	}
}

// A node without rate_limit only holds children.
func TestNodeWithoutLimit(t *testing.T) {
	c := mustLoad(t, write(t, descriptors("{key: a, descriptors: [{key: b, "+limit+"}]}")))
	if n := c.Domains["d"][0]; n.Limit != nil || n.Children[0].Limit == nil {
		t.Fatalf("node = %+v", n)
	}
}

// Two limits with one name would share buckets.
func TestNameCollision(t *testing.T) {
	_, err := Load(write(t, "valkey_addr: v:6379\ndomains:\n"+
		"  - {domain: a, descriptors: [{key: b.c, "+limit+"}]}\n"+
		"  - {domain: a.b, descriptors: [{key: c, "+limit+"}]}\n"))
	if err == nil || !strings.Contains(err.Error(), "a/b.c") || !strings.Contains(err.Error(), "a.b/c") {
		t.Fatalf("err = %v, want both paths named", err)
	}
}

func TestRejects(t *testing.T) {
	const head = "valkey_addr: v:6379\n"
	ok := descriptors("{key: k, " + limit + "}")
	cases := []struct{ name, yaml, want string }{
		{"unknown key", "typo: 1\n" + ok, "field"},
		{"unsupported replaces", descriptors("{key: k, rate_limit: {unit: second, requests_per_unit: 1, replaces: [{name: x}]}}"), "field"},
		{"second document", ok + "---\n" + ok, "one YAML document"},
		{"no domains", head, "domains"},
		{"empty domain name", head + "domains: [{descriptors: [{key: k, " + limit + "}]}]\n", "domain"},
		{"duplicate domain", head + "domains:\n  - {domain: d, descriptors: [{key: a, " + limit + "}]}\n  - {domain: d, descriptors: [{key: b, " + limit + "}]}\n", "duplicate domain"},
		{"no descriptors", head + "domains: [{domain: d}]\n", "descriptors"},
		{"missing key", descriptors("{value: x, " + limit + "}"), "key"},
		{"key with space", descriptors("{key: 'a b', " + limit + "}"), "key"},
		{"wildcard value", descriptors("{key: k, value: 'a*', " + limit + "}"), "*"},
		{"empty value", descriptors("{key: k, value: '', " + limit + "}"), "value"},
		{"null value", descriptors("{key: k, value: null, " + limit + "}"), "null"},
		{"blank value", head + "domains:\n  - domain: d\n    descriptors:\n      - key: k\n        value:\n        " + limit + "\n", "null"},
		{"blank rate_limit", descriptors("{key: a, rate_limit: , descriptors: [{key: b, " + limit + "}]}"), "null"},
		{"null list item", descriptors("{key: k, " + limit + "}, null"), "null"},
		{"empty file", "# only a comment\n", "empty"},
		{"duplicate sibling", descriptors("{key: k, " + limit + "}, {key: k, " + limit + "}"), "duplicate"},
		{"nested error", descriptors("{key: a, descriptors: [{key: 'b b', " + limit + "}]}"), "key"},
		{"leaf without limit", descriptors("{key: k}"), "rate_limit"},
		{"shadow without limit", descriptors("{key: a, shadow_mode: true, descriptors: [{key: b, " + limit + "}]}"), "shadow_mode"},
		{"shadow unlimited", descriptors("{key: k, shadow_mode: true, rate_limit: {unlimited: true}}"), "shadow_mode"},
		{"unit week", descriptors("{key: k, rate_limit: {unit: week, requests_per_unit: 1}}"), "unit"},
		{"zero requests", descriptors("{key: k, rate_limit: {unit: second, requests_per_unit: 0}}"), "requests_per_unit"},
		{"rate too high", descriptors("{key: k, rate_limit: {unit: second, requests_per_unit: 2000000}}"), "requests_per_unit 2000000"},
		{"zero burst", descriptors("{key: k, rate_limit: {unit: second, requests_per_unit: 1, burst: 0}}"), "burst"},
		{"unlimited with numbers", descriptors("{key: k, rate_limit: {unlimited: true, requests_per_unit: 1}}"), "unlimited"},
		{"generated name too long", descriptors("{key: " + strings.Repeat("k", 64) + ", " + limit + "}"), "rate_limit.name"},
		{"bad explicit name", descriptors("{key: k, rate_limit: {name: 'a b', unit: second, requests_per_unit: 1}}"), "name"},
		{"zero store_timeout", "store_timeout: 0s\n" + ok, "store_timeout"},
		{"missing valkey_addr", strings.TrimPrefix(ok, head), "valkey_addr"},
		{"bad grpc_listen", "grpc_listen: '8081'\n" + ok, "grpc_listen"},
		{"bad metrics_listen", "metrics_listen: '9091'\n" + ok, "metrics_listen"},
		{"same port", "metrics_listen: '127.0.0.1:8081'\n" + ok, "port"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := write(t, tc.yaml)
			_, err := Load(p)
			if err == nil {
				t.Fatalf("loaded, want an error containing %q", tc.want)
			}
			// The temp path holds the subtest name, which would match almost any want.
			if msg := strings.ReplaceAll(err.Error(), p, ""); !strings.Contains(msg, tc.want) {
				t.Fatalf("err = %q, want one containing %q", msg, tc.want)
			}
		})
	}
}

func TestLoadMissingFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "nope.yaml")); err == nil {
		t.Fatal("want an error")
	}
}

// The error is logged, so it must not repeat a password from the file.
func TestValkeyAddrErrorOmitsCredentials(t *testing.T) {
	for _, addr := range []string{"redis://:hunter2@v:6379", "bob:hunter2@v:6379", "hunter2@v:6379"} {
		_, err := Load(write(t, strings.Replace(descriptors("{key: k, "+limit+"}"), "v:6379", "'"+addr+"'", 1)))
		if err == nil || strings.Contains(err.Error(), "hunter2") || !strings.Contains(err.Error(), "valkey_addr") {
			t.Errorf("err = %v", err)
		}
	}
}

func TestParseMatchesLoad(t *testing.T) {
	raw, err := os.ReadFile(example)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := Parse(raw)
	if err != nil || !reflect.DeepEqual(parsed, mustLoad(t, example)) {
		t.Fatalf("Parse = %+v, %v; differs from Load", parsed, err)
	}
}
