//go:build integration

package control

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/Adarsh619/infinity-void/internal/keyhash"
	"github.com/Adarsh619/infinity-void/internal/keystore"
	"github.com/Adarsh619/infinity-void/internal/obs"
)

const (
	adminKey   = "ADMIN-KEY-FOR-TESTS"
	viewerKey  = "VIEWER-KEY-FOR-TESTS"
	revokedKey = "REVOKED-KEY-FOR-TESTS"
	nodeKey    = "NODE-KEY-FOR-TESTS"
	otherKey   = "PARTNER-KEY-FOR-TESTS" // a role the API doesn't know
)

type testAPI struct {
	*API
	store  *Store
	hasher *keyhash.Hasher
	logs   *bytes.Buffer
	reader *sdkmetric.ManualReader
}

func newAPI(t *testing.T) *testAPI {
	t.Helper()
	h, err := keyhash.New([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	keys := "keys:\n"
	for _, k := range [][3]string{{"alice", "admin", adminKey}, {"vic", "viewer", viewerKey}, {"old", "admin", revokedKey}, {"edge", "node", nodeKey}, {"shop", "partner", otherKey}} {
		keys += fmt.Sprintf("  - {id: %s, tenant: %s, hash: %s, revoked: %v}\n", k[0], k[1], h.Sum(k[2]), k[2] == revokedKey)
	}
	p := filepath.Join(t.TempDir(), "admin-keys.yaml")
	if err := os.WriteFile(p, []byte(keys), 0o600); err != nil {
		t.Fatal(err)
	}
	admins, err := keystore.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	a := &testAPI{store: newStore(t), hasher: h, logs: &bytes.Buffer{}, reader: sdkmetric.NewManualReader()}
	m, err := obs.NewMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(a.reader)))
	if err != nil {
		t.Fatal(err)
	}
	a.API = NewAPI(a.store, func() *keystore.Store { return admins }, h, m, slog.New(slog.NewJSONHandler(a.logs, nil)))
	return a
}

// do sends one request; key "" sends no Authorization header.
func (a *testAPI) do(key, method, target, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, r)
	return rec
}

// want checks the status and, for errors, the code; it returns the JSON body.
func want(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) map[string]any {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status %d, want %d: %s", rec.Code, status, rec.Body)
	}
	m := map[string]any{}
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("not JSON: %q", rec.Body)
	}
	if code != "" && (m["error"] != code || rec.Header().Get("Content-Type") != "application/json") {
		t.Fatalf("body %v (%s), want error %q", m, rec.Header().Get("Content-Type"), code)
	}
	return m
}

// gatewayDoc is a valid gateway document; n makes it unique.
func gatewayDoc(n int) string {
	return fmt.Sprintf("valkey_addr: v:6379\nroutes:\n  - {path_prefix: /r%d, upstream: 'http://up:80', key: ip, policy: {name: p, rate: 1, period: 1s, burst: 1}}\n", n)
}

const versions = "/v1/configs/gateway/versions"

func TestAuth(t *testing.T) {
	a := newAPI(t)
	for name, header := range map[string][]string{
		"none":         nil,
		"empty":        {""},
		"wrong scheme": {"Basic " + adminKey},
		"no key":       {"Bearer "},
		"unknown key":  {"Bearer nope"},
		"revoked key":  {"Bearer " + revokedKey},
		"two headers":  {"Bearer " + adminKey, "Bearer nope"},
		"huge key":     {"Bearer " + strings.Repeat("k", 10_000)},
	} {
		r := httptest.NewRequest("GET", "/v1/audit", nil)
		r.Header["Authorization"] = header
		rec := httptest.NewRecorder()
		a.ServeHTTP(rec, r)
		if want(t, rec, 401, "unauthorized"); rec.Header().Get("WWW-Authenticate") != "Bearer" {
			t.Errorf("%s: no WWW-Authenticate header", name)
		}
	}
	want(t, a.do(otherKey, "GET", "/v1/audit", ""), 403, "forbidden")
	r := httptest.NewRequest("GET", "/v1/audit", nil)
	r.Header.Set("Authorization", "bearer "+viewerKey) // the scheme is case-insensitive (RFC 9110)
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, r)
	want(t, rec, 200, "")
}

// Driven by the API's own table, so a new endpoint is covered at once.
func TestRolesOnEveryRoute(t *testing.T) {
	a := newAPI(t)
	fill := strings.NewReplacer("{kind}", "gateway", "{version}", "1", "{id}", "k")
	checked := 0
	for _, rt := range a.routes {
		method, path, _ := strings.Cut(rt.pattern, " ")
		if rt.role == "" {
			if path != "/healthz" && path != "/readyz" && rt.pattern != "/" {
				t.Errorf("%s needs no key", rt.pattern)
			}
			continue
		}
		checked++
		if rec := a.do("", method, fill.Replace(path), "{}"); rec.Code != 401 {
			t.Errorf("%s without a key: %d, want 401", rt.pattern, rec.Code)
		}
		if rec := a.do(viewerKey, method, fill.Replace(path), "{}"); (rec.Code == 403) != (rt.role != "viewer") {
			t.Errorf("%s (%s) as viewer: %d", rt.pattern, rt.role, rec.Code)
		}
		if rec := a.do(nodeKey, method, fill.Replace(path), "{}"); (rec.Code == 403) != (rt.role != "node") {
			t.Errorf("%s (%s) as node: %d", rt.pattern, rt.role, rec.Code)
		}
		if rt.role == "node" && rt.pattern != "POST /v1/nodes/poll" {
			t.Errorf("%s is open to nodes", rt.pattern)
		}
		if method != "GET" && rt.role == "viewer" {
			t.Errorf("%s changes things but is open to %s", rt.pattern, rt.role)
		}
	}
	if checked < 5 {
		t.Errorf("only %d routes checked", checked)
	}
	if n := seq(t, a.store); n != 0 {
		t.Errorf("a viewer or stranger changed something: seq = %d", n)
	}
}

func TestConfigLifecycle(t *testing.T) {
	a := newAPI(t)
	raw, err := os.ReadFile("../../deploy/compose/gateway.yaml")
	if err != nil {
		t.Fatal(err)
	}
	doc := strings.Replace(string(raw), "api_keys_file: /etc/infinity-void/keys.yaml", "api_keys_file: keys.yaml", 1)

	v := want(t, a.do(adminKey, "POST", versions+"?comment=first+one", doc), 201, "")
	if v["version"] != 1.0 || v["comment"] != "first one" || v["created_by"] != "alice" || v["active"] != false {
		t.Errorf("created %v", v)
	}
	if again := want(t, a.do(adminKey, "POST", versions, doc), 200, ""); again["version"] != 1.0 {
		t.Errorf("same document: %v, want version 1", again)
	}
	rec := a.do(viewerKey, "GET", versions+"/1", "")
	if rec.Code != 200 || rec.Body.String() != doc || rec.Header().Get("Content-Type") != "application/yaml" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("document changed on the way: %d %v", rec.Code, rec.Header())
	}

	const activate = "/v1/configs/gateway/activate"
	if got := want(t, a.do(adminKey, "POST", activate, `{"version":1,"expected":0}`), 200, ""); got["active"] != 1.0 {
		t.Errorf("activated: %v", got)
	}
	want(t, a.do(adminKey, "POST", versions, gatewayDoc(2)), 201, "")
	if got := want(t, a.do(adminKey, "POST", activate, `{"version":2,"expected":0}`), 409, "conflict"); got["active"] != 1.0 {
		t.Errorf("conflict doesn't name the active version: %v", got)
	}
	want(t, a.do(adminKey, "POST", activate, `{"version":9,"expected":1}`), 404, "not_found")
	want(t, a.do(adminKey, "POST", activate, `{}`), 409, "conflict")

	list := want(t, a.do(viewerKey, "GET", versions+"?limit=1&before=2", ""), 200, "")["versions"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["version"] != 1.0 || list[0].(map[string]any)["active"] != true {
		t.Errorf("list = %v", list)
	}
	entries := want(t, a.do(viewerKey, "GET", "/v1/audit", ""), 200, "")["entries"].([]any)
	if len(entries) != 3 {
		t.Fatalf("%d audit entries, want 3", len(entries))
	}
	if e := entries[1].(map[string]any); e["actor"] != "alice" || e["action"] != "config.activate" || e["target"] != "gateway/1" {
		t.Errorf("audit entry = %v", e)
	}

	// ratelimitd documents go through their own loader.
	want(t, a.do(adminKey, "POST", "/v1/configs/ratelimitd/versions", gatewayDoc(1)), 400, "invalid_config")
	raw, err = os.ReadFile("../../deploy/compose/ratelimitd.yaml")
	if err != nil {
		t.Fatal(err)
	}
	want(t, a.do(adminKey, "POST", "/v1/configs/ratelimitd/versions", string(raw)), 201, "")
}

// Empty lists are [], which clients can loop over, not null.
func TestEmptyLists(t *testing.T) {
	a := newAPI(t)
	for _, path := range []string{versions, "/v1/audit"} {
		if body := a.do(viewerKey, "GET", path, "").Body.String(); !strings.Contains(body, ":[]") {
			t.Errorf("%s: %s", path, body)
		}
	}
}

func TestConfigRejected(t *testing.T) {
	a := newAPI(t)
	raw, err := os.ReadFile("../../deploy/compose/ratelimitd.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ doc, detail string }{
		"empty":            {"", "empty"},
		"broken YAML":      {"routes: [", "yaml"},
		"unknown field":    {"typo: 1\n" + gatewayDoc(1), "typo"},
		"other kind":       {string(raw), "field"},
		"foreign key file": {"api_keys_file: /etc/other.yaml\n" + gatewayDoc(1), "keys.yaml"},
		"password":         {strings.Replace(gatewayDoc(1), "http://up", "http://bob:hunter2@up", 1), "upstream"},
		"UTF-16":           {"\xff\xfe" + strings.Join(strings.Split(gatewayDoc(1), ""), "\x00") + "\x00", ""},
	} {
		t.Run(name, func(t *testing.T) {
			rec := a.do(adminKey, "POST", versions, tc.doc)
			got := want(t, rec, 400, "")
			if detail, _ := got["detail"].(string); !strings.Contains(detail, tc.detail) || strings.Contains(rec.Body.String(), "hunter2") {
				t.Errorf("answer = %v, want a detail containing %q", got, tc.detail)
			}
		})
	}
	if n := seq(t, a.store); n != 0 {
		t.Errorf("something was stored: seq = %d", n)
	}
}

func TestLimits(t *testing.T) {
	a := newAPI(t)
	const activate = "/v1/configs/gateway/activate"
	big := gatewayDoc(1) + "#" + strings.Repeat("x", 128<<10)
	for name, tc := range map[string]struct {
		method, target, body string
		status               int
		code                 string
	}{
		"body over 128 KiB":   {"POST", versions, big, 413, "body_too_large"},
		"JSON over 4 KiB":     {"POST", activate, `{"version":` + strings.Repeat(" ", 5000) + `1}`, 413, "body_too_large"},
		"unknown JSON field":  {"POST", activate, `{"version":1,"force":true}`, 400, "bad_request"},
		"two JSON values":     {"POST", activate, `{"version":1}{}`, 400, "bad_request"},
		"JSON list":           {"POST", activate, `[1]`, 400, "bad_request"},
		"not JSON":            {"POST", activate, "version: 1", 400, "bad_request"},
		"long comment":        {"POST", versions + "?comment=" + strings.Repeat("c", 201), gatewayDoc(1), 400, "bad_request"},
		"broken comment":      {"POST", versions + "?comment=%ff", gatewayDoc(1), 400, "bad_request"},
		"limit 0":             {"GET", versions + "?limit=0", "", 400, "bad_request"},
		"limit 201":           {"GET", "/v1/audit?limit=201", "", 400, "bad_request"},
		"limit x":             {"GET", versions + "?limit=x", "", 400, "bad_request"},
		"negative before":     {"GET", "/v1/audit?before=-1", "", 400, "bad_request"},
		"unknown kind":        {"GET", "/v1/configs/nope/versions", "", 404, "not_found"},
		"unknown kind upload": {"POST", "/v1/configs/nope/versions", gatewayDoc(1), 404, "not_found"},
		"unknown kind active": {"POST", "/v1/configs/nope/activate", `{"version":1,"expected":5}`, 404, "not_found"},
		"broken query":        {"POST", versions + "?comment=abc%zz", gatewayDoc(1), 400, "bad_request"},
		"unclean path":        {"GET", "//v1/audit", "", 404, "not_found"},
		"dot segments":        {"GET", "/v1/x/../audit", "", 404, "not_found"},
		"unknown version":     {"GET", versions + "/7", "", 404, "not_found"},
		"version x":           {"GET", versions + "/x", "", 404, "not_found"},
		"unknown path":        {"GET", "/v1/nope", "", 404, "not_found"},
		"wrong method":        {"DELETE", versions, "", 404, "not_found"},
	} {
		t.Run(name, func(t *testing.T) { want(t, a.do(adminKey, tc.method, tc.target, tc.body), tc.status, tc.code) })
	}
	// 200 characters, not bytes, are fine; so are the extremes of limit.
	want(t, a.do(adminKey, "POST", versions+"?comment="+strings.Repeat("%C3%A9", 200), gatewayDoc(1)), 201, "")
	want(t, a.do(adminKey, "GET", versions+"?limit=200", ""), 200, "")
}

// explodingBody fails the test if anyone reads it.
type explodingBody struct{ t *testing.T }

func (b explodingBody) Read([]byte) (int, error) { b.t.Error("body read"); return 0, io.EOF }

func TestBodyNotReadBeforeAuth(t *testing.T) {
	a := newAPI(t)
	for _, key := range []string{"nope", viewerKey} {
		r := httptest.NewRequest("POST", versions, explodingBody{t})
		r.Header.Set("Authorization", "Bearer "+key)
		a.ServeHTTP(httptest.NewRecorder(), r)
	}
}

func TestStoreDown(t *testing.T) {
	a := newAPI(t)
	if rec := a.do("", "GET", "/readyz", ""); rec.Code != 200 {
		t.Fatalf("/readyz with a working store: %d", rec.Code)
	}
	a.store.Close()
	begin := time.Now()
	want(t, a.do(viewerKey, "GET", "/v1/audit", ""), 503, "store_unavailable")
	want(t, a.do(adminKey, "POST", versions, gatewayDoc(1)), 503, "store_unavailable")
	want(t, a.do("", "GET", "/readyz", ""), 503, "store_unavailable")
	if rec := a.do("", "GET", "/healthz", ""); rec.Code != 200 || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("/healthz = %d %v, want 200: it is liveness only", rec.Code, rec.Header())
	}
	if strings.Contains(a.logs.String(), "/healthz") || !strings.Contains(a.logs.String(), `"path":"/readyz","status":503`) {
		t.Errorf("want failed probes in the log and successful ones left out:\n%s", a.logs)
	}
	if took := time.Since(begin); took > 6*time.Second {
		t.Errorf("took %v", took)
	}
	if !strings.Contains(a.logs.String(), "closed pool") {
		t.Errorf("the cause is not in the log:\n%s", a.logs)
	}
}

func TestRequestLog(t *testing.T) {
	a := newAPI(t)
	a.do(adminKey, "POST", versions+"?comment=SECRETCOMMENT", gatewayDoc(1)+"# SECRETBODY\n")
	a.do("WRONGKEY", "GET", "/v1/audit?before=12345", "")
	var lines []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(a.logs.String()), "\n") {
		m := map[string]any{}
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, m)
	}
	if len(lines) != 2 {
		t.Fatalf("%d lines for 2 requests:\n%s", len(lines), a.logs)
	}
	if l := lines[0]; l["method"] != "POST" || l["path"] != versions || l["status"] != 201.0 || l["actor"] != "alice" || l["duration_ms"] == nil {
		t.Errorf("line = %v", l)
	}
	if l := lines[1]; l["status"] != 401.0 || l["actor"] != "" {
		t.Errorf("line = %v", l)
	}
	for _, secret := range []string{adminKey, a.hasher.Sum(adminKey), "WRONGKEY", "SECRETCOMMENT", "SECRETBODY", "12345"} {
		if strings.Contains(a.logs.String(), secret) {
			t.Errorf("the log contains %q", secret)
		}
	}
}

func TestControlMetric(t *testing.T) {
	a := newAPI(t)
	a.do(viewerKey, "GET", versions+"/1", "")
	a.do(viewerKey, "GET", "/v1/made-up-by-a-client", "")
	var rm metricdata.ResourceMetrics
	if err := a.reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, m := range rm.ScopeMetrics[0].Metrics {
		if m.Name == "iv_control_requests_total" {
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				route, _ := dp.Attributes.Value("route")
				code, _ := dp.Attributes.Value("code")
				got[fmt.Sprintf("%s=%d", route.AsString(), code.AsInt64())] = dp.Value
			}
		}
	}
	if len(got) != 2 || got["GET /v1/configs/{kind}/versions/{version}=404"] != 1 || got["none=404"] != 1 {
		t.Errorf("iv_control_requests_total = %v", got)
	}
}

// yaml.v3 compares every key with every other: a document at the size limit
// must still be judged quickly, and the answer must stay small.
func TestWorstCaseDocument(t *testing.T) {
	a := newAPI(t)
	var b strings.Builder
	for i := 0; b.Len() < maxDocument-10; i++ {
		fmt.Fprintf(&b, "k%d: 1\n", i)
	}
	begin := time.Now()
	rec := a.do(adminKey, "POST", versions, b.String())
	took := time.Since(begin)
	want(t, rec, 400, "invalid_config")
	if t.Logf("%d bytes took %v, answer %d bytes", b.Len(), took, rec.Body.Len()); took > 10*time.Second || rec.Body.Len() > 2000 {
		t.Errorf("took %v and answered %d bytes", took, rec.Body.Len())
	}
}

// A crash must show up in the log and the metric like any other failure.
func TestPanicIsRecorded(t *testing.T) {
	a := newAPI(t)
	a.admins = func() *keystore.Store { panic("boom") }
	func() {
		defer func() {
			if recover() != "boom" {
				t.Error("the panic was swallowed; net/http has to see it")
			}
		}()
		a.do(viewerKey, "GET", "/v1/audit", "")
	}()
	if !strings.Contains(a.logs.String(), `"path":"/v1/audit","status":500`) {
		t.Errorf("log = %q, want the request with status 500", a.logs)
	}
}

// Someone closing their terminal is not a database failure.
func TestClientGone(t *testing.T) {
	a := newAPI(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := httptest.NewRequest("GET", "/v1/audit", nil).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer "+viewerKey)
	a.ServeHTTP(httptest.NewRecorder(), r)
	if strings.Contains(a.logs.String(), "store failed") || !strings.Contains(a.logs.String(), `"status":499`) {
		t.Errorf("log = %s, want status 499 and no store error", a.logs)
	}
}

// Refusing a request must not wait for a body nobody will read.
func TestRefusalDoesNotWaitForBody(t *testing.T) {
	a := newAPI(t)
	srv := httptest.NewServer(a)
	defer srv.Close()
	for name, tc := range map[string]struct {
		key    string
		length int
		status string
	}{"no key": {"", 1000, "401"}, "viewer": {viewerKey, 1000, "403"}, "too large": {adminKey, 10 << 20, "413"}} {
		c, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		_, _ = fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n", versions, tc.key, tc.length)
		if tc.status == "413" {
			_, _ = c.Write(make([]byte, maxDocument+1))
		}
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Errorf("%s: no answer: %v", name, err)
		} else if body, err := io.ReadAll(resp.Body); err != nil || !strings.HasPrefix(resp.Status, tc.status) || !resp.Close || len(body) == 0 {
			t.Errorf("%s: %s, close=%v, %v; want %s and Connection: close", name, resp.Status, resp.Close, err, tc.status)
		}
		_ = c.Close()
	}
}

const keysPath = "/v1/keys"

func TestCreateKey(t *testing.T) {
	a := newAPI(t)
	got := want(t, a.do(adminKey, "POST", keysPath, `{"id":"app","tenant":"acme"}`), 201, "")
	key, _ := got["key"].(string)
	if len(key) != 26 || got["id"] != "app" || got["tenant"] != "acme" || got["created_by"] != "alice" || got["revoked_at"] != nil {
		t.Fatalf("created %v", got)
	}
	var hash, everything string
	if err := a.store.pool.QueryRow(context.Background(),
		"SELECT hash, (SELECT string_agg(k::text, '') FROM api_keys k) || (SELECT string_agg(l::text, '') FROM audit_log l) FROM api_keys").Scan(&hash, &everything); err != nil {
		t.Fatal(err)
	}
	if hash != a.hasher.Sum(key) {
		t.Error("the stored hash is not the one a gateway would look up")
	}
	if strings.Contains(everything, key) {
		t.Error("the key itself is in the database")
	}
	if strings.Contains(a.logs.String(), key) || strings.Contains(a.logs.String(), hash) {
		t.Error("the key or its hash is in the log")
	}

	rec := a.do(adminKey, "POST", keysPath, `{"id":"app","tenant":"other"}`)
	if want(t, rec, 409, "exists"); strings.Contains(rec.Body.String(), `"key"`) {
		t.Errorf("a refused request shows a key: %s", rec.Body)
	}
	// Every part of the key is random, not just the end.
	again, _ := want(t, a.do(adminKey, "POST", keysPath, `{"id":"app2","tenant":"acme"}`), 201, "")["key"].(string)
	for i := 0; i+6 <= len(key) && len(again) == len(key); i++ {
		if key[i:i+6] == again[i:i+6] {
			t.Errorf("two keys share characters %d to %d", i, i+6)
		}
	}
}

func TestImportKey(t *testing.T) {
	a := newAPI(t)
	hash := a.hasher.Sum("a key made with ivkey")
	rec := a.do(adminKey, "POST", keysPath, `{"id":"old","tenant":"acme","hash":"`+hash+`"}`)
	if got := want(t, rec, 201, ""); got["id"] != "old" || strings.Contains(rec.Body.String(), `"key"`) || strings.Contains(rec.Body.String(), hash) {
		t.Errorf("imported: %s", rec.Body)
	}
	if n := count(t, a.store, "SELECT count(*) FROM api_keys WHERE hash = '"+hash+"'"); n != 1 {
		t.Error("the hash was not stored as given")
	}
	rec = a.do(adminKey, "POST", keysPath, `{"id":"copy","tenant":"acme","hash":"`+hash+`"}`)
	if want(t, rec, 409, "exists"); strings.Contains(rec.Body.String(), hash) {
		t.Errorf("the answer repeats the hash: %s", rec.Body)
	}
	// An admin key must not also open the gateways.
	want(t, a.do(adminKey, "POST", keysPath, `{"id":"admin-copy","tenant":"acme","hash":"`+a.hasher.Sum(viewerKey)+`"}`), 400, "bad_request")
	// A broken import must fail, never fall back to making a new key.
	for _, field := range []string{`"hash":""`, `"hash":null`, `"hash":"` + hash + `","hash":null`, `"hash":7`, `"HASH":null`} {
		want(t, a.do(adminKey, "POST", keysPath, `{"id":"bad","tenant":"acme",`+field+`}`), 400, "bad_request")
	}
	// Someone pasting the key instead of its hash must not see it repeated.
	for _, bad := range []string{"PLAINTEXTKEY", strings.ToUpper(hash), hash[1:], hash + "0"} {
		rec := a.do(adminKey, "POST", keysPath, `{"id":"bad","tenant":"acme","hash":"`+bad+`"}`)
		if want(t, rec, 400, "bad_request"); strings.Contains(rec.Body.String(), bad) {
			t.Errorf("the answer repeats the value: %s", rec.Body)
		}
	}
	if strings.Contains(a.logs.String(), hash) || strings.Contains(a.logs.String(), "PLAINTEXTKEY") {
		t.Error("the hash or key is in the log")
	}
}

func TestKeyNames(t *testing.T) {
	a := newAPI(t)
	for _, body := range []string{
		`{}`, `{"id":"app"}`, `{"tenant":"acme"}`, `{"id":"a b","tenant":"acme"}`, `{"id":"app","tenant":"a/b"}`,
		`{"id":"` + strings.Repeat("i", 65) + `","tenant":"acme"}`, `{"id":"app\n","tenant":"acme"}`,
	} {
		want(t, a.do(adminKey, "POST", keysPath, body), 400, "bad_request")
	}
	if n := seq(t, a.store); n != 0 {
		t.Errorf("something was stored: seq = %d", n)
	}
}

func TestListKeys(t *testing.T) {
	a := newAPI(t)
	if body := a.do(viewerKey, "GET", keysPath, "").Body.String(); !strings.Contains(body, `"keys":[]`) {
		t.Errorf("empty list = %s", body)
	}
	for _, id := range []string{"c", "a", "b"} {
		want(t, a.do(adminKey, "POST", keysPath, `{"id":"`+id+`","tenant":"acme"}`), 201, "")
	}
	list := func(query string) (ids string) {
		rec := a.do(viewerKey, "GET", keysPath+query, "")
		for _, k := range want(t, rec, 200, "")["keys"].([]any) {
			ids += k.(map[string]any)["id"].(string)
		}
		if strings.Contains(rec.Body.String(), "hash") {
			t.Errorf("the list shows hashes: %s", rec.Body)
		}
		return ids
	}
	if got := list("?limit=2") + "|" + list("?after=b"); got != "ab|c" {
		t.Errorf("pages = %q, want ab|c", got)
	}
	want(t, a.do(viewerKey, "GET", keysPath+"?limit=0", ""), 400, "bad_request")
	want(t, a.do(viewerKey, "GET", keysPath+"?after=%00", ""), 400, "bad_request")
	want(t, a.do(viewerKey, "GET", keysPath+"?before=5", ""), 400, "bad_request") // these page by after
}

func TestRevokeKey(t *testing.T) {
	a := newAPI(t)
	want(t, a.do(adminKey, "POST", keysPath, `{"id":"app","tenant":"acme"}`), 201, "")
	for range 2 {
		if got := want(t, a.do(adminKey, "POST", keysPath+"/app/revoke", ""), 200, ""); got["id"] != "app" || got["revoked"] != true {
			t.Errorf("revoked: %v", got)
		}
	}
	want(t, a.do(adminKey, "POST", keysPath+"/PASTEDKEY/revoke", ""), 404, "not_found")
	if strings.Contains(a.logs.String(), "PASTEDKEY") {
		t.Error("a key pasted instead of its id is in the log")
	}
	if got := actions(t, a.store); len(got) != 2 || got[1] != "alice key.revoke app" {
		t.Errorf("audit = %q, want one create and one revoke", got)
	}
	k := want(t, a.do(viewerKey, "GET", keysPath, ""), 200, "")["keys"].([]any)[0].(map[string]any)
	if k["revoked_at"] == nil {
		t.Errorf("list still shows the key as active: %v", k)
	}
	// A revoked id stays taken: reusing it would muddle the audit log.
	want(t, a.do(adminKey, "POST", keysPath, `{"id":"app","tenant":"acme"}`), 409, "exists")
}

func TestTypeErrorsAreReadable(t *testing.T) {
	a := newAPI(t)
	for _, body := range []string{`[]`, `"x"`, `{"version":"7"}`} {
		got := want(t, a.do(adminKey, "POST", "/v1/configs/gateway/activate", body), 400, "bad_request")
		if detail := got["detail"].(string); strings.Contains(detail, "Go ") || strings.Contains(detail, "struct") {
			t.Errorf("%s: detail shows Go internals: %s", body, detail)
		}
	}
}
