//go:build integration

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Adarsh619/infinity-void/internal/keyhash"
	"github.com/Adarsh619/infinity-void/internal/testport"
)

const (
	pepper   = "test-pepper-0123456789-0123456789-abc"
	adminKey = "ADMINKEYFORTESTS"
)

// newURL returns a URL for a new, empty schema in the test database.
func newURL(t *testing.T) string {
	t.Helper()
	base := os.Getenv("IV_TEST_DATABASE_URL")
	if base == "" {
		t.Fatal("IV_TEST_DATABASE_URL is not set") // not a skip: CI must not pass without these tests
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("m_%d", time.Now().UnixNano())
	if _, err := conn.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = conn.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		_ = conn.Close(ctx)
	})
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}

func writeAdminKeys(t *testing.T, path string, keys ...string) {
	t.Helper()
	h, err := keyhash.New([]byte(pepper))
	if err != nil {
		t.Fatal(err)
	}
	yaml := "keys:\n"
	for i, k := range keys {
		yaml += fmt.Sprintf("  - {id: admin-%d, tenant: admin, hash: %s}\n", i, h.Sum(k))
	}
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
}

// newOptions is a working setup on free loopback ports.
func newOptions(t *testing.T) options {
	t.Helper()
	t.Setenv(keyhash.EnvVar, pepper)
	o := options{listen: testport.Addr(t), metricsListen: testport.Addr(t), adminKeysFile: filepath.Join(t.TempDir(), "admin-keys.yaml")}
	writeAdminKeys(t, o.adminKeysFile, adminKey)
	return o
}

// start runs the process until stop, which returns run's result.
func start(t *testing.T, o options, logs io.Writer) (stop func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- run(ctx, func() {}, o, slog.New(slog.NewJSONHandler(logs, nil))) }()
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if c, err := net.Dial("tcp", o.listen); err == nil {
			_ = c.Close()
			break
		}
		select {
		case err := <-done:
			t.Fatalf("run ended early: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("not listening after 15s")
		}
	}
	return func() error {
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(14 * time.Second): // Compose kills after 15s
			t.Fatal("run did not stop")
			return nil
		}
	}
}

func do(t *testing.T, c *http.Client, method, url, key, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(b)
}

const gatewayDoc = "valkey_addr: v:6379\n" +
	"routes: [{path_prefix: /a, upstream: 'http://up:80', key: ip, policy: {name: p, rate: 1, period: 1s, burst: 1}}]\n"

// The whole process: serve, change something, report it, stop.
func TestRun(t *testing.T) {
	o := newOptions(t)
	t.Setenv("IV_DATABASE_URL", newURL(t))
	stop := start(t, o, io.Discard)
	base := "http://" + o.listen
	c := http.DefaultClient
	for _, tc := range []struct {
		method, path, key, body string
		want                    int
	}{
		{"GET", "/healthz", "", "", 200},
		{"GET", "/readyz", "", "", 200},
		{"GET", "/v1/audit", "", "", 401},
		{"POST", "/v1/configs/gateway/versions", adminKey, gatewayDoc, 201},
		{"POST", "/v1/configs/gateway/activate", adminKey, `{"version":1,"expected":0}`, 200},
		{"GET", "/metrics", adminKey, "", 404}, // only on the metrics listener
	} {
		if got, body := do(t, c, tc.method, base+tc.path, tc.key, tc.body); got != tc.want {
			t.Errorf("%s %s = %d, want %d: %s", tc.method, tc.path, got, tc.want, body)
		}
	}
	if _, body := do(t, c, "GET", "http://"+o.metricsListen+"/metrics", "", ""); !strings.Contains(body, "iv_control_requests_total{") {
		t.Error("no iv_control_requests_total on the metrics listener")
	}
	if got, _ := do(t, c, "GET", "http://"+o.metricsListen+"/healthz", "", ""); got != 200 {
		t.Errorf("metrics /healthz = %d", got)
	}
	if err := stop(); err != nil {
		t.Errorf("run = %v, want nil", err)
	}
}

// A request in flight at SIGTERM still gets its answer, database included.
func TestRunDrains(t *testing.T) {
	o := newOptions(t)
	t.Setenv("IV_DATABASE_URL", newURL(t))
	stop := start(t, o, io.Discard)
	c, err := net.Dial("tcp", o.listen)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	body := `{"id":"app","tenant":"acme"}`
	if _, err := fmt.Fprintf(c, "POST /v1/keys HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n%s", adminKey, len(body), body[:5]); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond) // let the handler start reading
	time.AfterFunc(300*time.Millisecond, func() { _, _ = io.WriteString(c, body[5:]) })
	if err := stop(); err != nil {
		t.Errorf("run = %v, want nil", err)
	}
	_ = c.SetReadDeadline(time.Now().Add(time.Second))
	if resp, err := http.ReadResponse(bufio.NewReader(c), nil); err != nil || resp.StatusCode != 201 {
		t.Errorf("in-flight request: %v, %v; want 201", resp, err)
	}
}

// Waiting polls must not use up the drain.
func TestRunStopsWithWaitingPolls(t *testing.T) {
	o := newOptions(t)
	t.Setenv("IV_DATABASE_URL", newURL(t))
	stop := start(t, o, io.Discard)
	codes := make(chan int, 20)
	for i := range cap(codes) {
		go func() {
			req, _ := http.NewRequest("POST", "http://"+o.listen+"/v1/nodes/poll", strings.NewReader(fmt.Sprintf(`{"kind":"gateway","node":"n%d"}`, i)))
			req.Header.Set("Authorization", "Bearer "+adminKey)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				codes <- 0
				return
			}
			_ = resp.Body.Close()
			codes <- resp.StatusCode
		}()
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) { // until all have reported, so all wait
		if _, body := do(t, http.DefaultClient, "GET", "http://"+o.listen+"/v1/nodes", adminKey, ""); strings.Count(body, `"name"`) == cap(codes) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the polls never arrived")
		}
	}
	begin := time.Now()
	if err := stop(); err != nil {
		t.Errorf("run = %v, want nil", err)
	}
	if took := time.Since(begin); took > 3*time.Second {
		t.Errorf("stopping took %v", took)
	}
	for range cap(codes) {
		if c := <-codes; c != 204 {
			t.Errorf("a waiting poll got %d, want 204", c)
		}
	}
}

func TestRunFailsFast(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = busy.Close() }()
	db := newURL(t)
	for name, change := range map[string]func(o *options){
		"no pepper":         func(*options) { t.Setenv(keyhash.EnvVar, "") },
		"no database":       func(*options) { t.Setenv("IV_DATABASE_URL", "") },
		"no admin keys":     func(o *options) { o.adminKeysFile = "missing.yaml" },
		"public plaintext":  func(o *options) { o.listen = ":0" },
		"missing cert":      func(o *options) { o.tlsCert, o.tlsKey = "missing.pem", "missing.pem" },
		"port busy":         func(o *options) { o.listen = busy.Addr().String() },
		"metrics port busy": func(o *options) { o.metricsListen = busy.Addr().String() },
	} {
		t.Setenv("IV_DATABASE_URL", db)
		o := newOptions(t)
		change(&o)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := run(ctx, func() {}, o, slog.New(slog.DiscardHandler)); err == nil {
			t.Errorf("%s: run = nil, want an error", name)
		}
		cancel()
	}
}

func TestRunTLS(t *testing.T) {
	o := newOptions(t)
	t.Setenv("IV_DATABASE_URL", newURL(t))
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	o.tlsCert, o.tlsKey = filepath.Join(dir, "c"), filepath.Join(dir, "k")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(o.tlsCert, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(o.tlsKey, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	stop := start(t, o, io.Discard)
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(certPEM)
	// Without HTTP/2, which refuses old TLS versions by itself.
	client := func(maxVersion uint16) *http.Client {
		return &http.Client{Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{
			RootCAs: pool, MinVersion: tls.VersionTLS10, MaxVersion: maxVersion, //nolint:gosec // the test needs an old client
		}}}
	}
	if got, body := do(t, client(0), "GET", "https://"+o.listen+"/v1/audit", adminKey, ""); got != 200 {
		t.Errorf("HTTPS = %d: %s", got, body)
	}
	if resp, err := client(tls.VersionTLS11).Get("https://" + o.listen + "/healthz"); err == nil {
		_ = resp.Body.Close()
		t.Error("a TLS 1.1 client was accepted")
	}
	if resp, err := http.Get("http://" + o.listen + "/healthz"); err == nil {
		_ = resp.Body.Close()
		if resp.StatusCode == 200 {
			t.Error("plaintext was accepted on the TLS listener")
		}
	}
	if err := stop(); err != nil {
		t.Errorf("run = %v, want nil", err)
	}
}

func TestRunNeverLogsSecrets(t *testing.T) {
	const password = "s3cretDBpassword"
	good, err := url.Parse(newURL(t))
	if err != nil {
		t.Fatal(err)
	}
	dbPassword, _ := good.User.Password()
	var logs bytes.Buffer
	check := func(name, out string) {
		t.Helper()
		for _, secret := range []string{password, dbPassword + "@", pepper, adminKey} {
			if strings.Contains(out, secret) {
				t.Errorf("%s: output contains %q:\n%s", name, secret, out)
			}
		}
	}

	wrong := *good
	wrong.User = url.UserPassword(good.User.Username()+"x", password)
	for name, db := range map[string]string{
		"closed port":    "postgres://ivcontrol:" + password + "@127.0.0.1:1/db",
		"wrong password": wrong.String(),
		"bad URL":        "postgres://ivcontrol:" + password + "@host:notaport/db",
		"bad option":     "postgres://ivcontrol:" + password + "@127.0.0.1:1/db?sslmode=nope",
	} {
		o := newOptions(t)
		t.Setenv("IV_DATABASE_URL", db)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := run(ctx, func() {}, o, slog.New(slog.NewJSONHandler(&logs, nil)))
		cancel()
		if err == nil {
			t.Fatalf("%s: run = nil, want an error", name)
		}
		check(name, err.Error()) // main logs it
	}

	o := newOptions(t)
	t.Setenv("IV_DATABASE_URL", good.String())
	stop := start(t, o, &logs)
	do(t, http.DefaultClient, "GET", "http://"+o.listen+"/v1/audit", adminKey, "")
	do(t, http.DefaultClient, "POST", "http://"+o.listen+"/v1/keys/"+adminKey+"/revoke", adminKey, "")
	if err := stop(); err != nil {
		t.Error(err)
	}
	check("logs", logs.String())
}
