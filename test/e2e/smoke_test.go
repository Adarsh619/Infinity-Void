//go:build e2e

// Package e2e runs against a live stack:
//
//	docker compose -f deploy/compose/docker-compose.yml up -d --build
//	go test -tags=e2e ./test/e2e/ -v
package e2e

import (
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func baseURL() string {
	if u := os.Getenv("GATEWAY_URL"); u != "" {
		return u
	}
	return "http://localhost:8080"
}

// /api/echo is limited per IP: 10/s with burst 10 (deploy/compose/gateway.yaml).
func TestSmoke(t *testing.T) {
	c := &http.Client{Timeout: 5 * time.Second}
	var codes []int
	var retryAfter string
	for range 20 {
		resp, err := c.Get(baseURL() + "/api/echo")
		if err != nil {
			t.Fatalf("GET /api/echo: %v (is the compose stack up?)", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		codes = append(codes, resp.StatusCode)
		if resp.StatusCode == http.StatusTooManyRequests && retryAfter == "" {
			retryAfter = resp.Header.Get("Retry-After")
		}
	}

	// The burst of 10 passes. The bucket refills at 10/s while the loop runs,
	// so a few later requests may pass too; the count after 10 isn't pinned.
	for i, code := range codes[:10] {
		if code != http.StatusOK {
			t.Fatalf("request %d: status %d, want 200 (codes %v)", i+1, code, codes)
		}
	}
	if retryAfter == "" {
		t.Fatalf("no 429 with Retry-After in 20 rapid requests (codes %v)", codes)
	}
}

func TestPartnerNeedsKey(t *testing.T) {
	resp, err := http.Get(baseURL() + "/api/partner")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401 without X-API-Key", resp.StatusCode)
	}
}

// devKey is the DEV-ONLY key in deploy/compose/keys.dev.yaml, minted with the
// compose default pepper. It grants nothing outside the local stack.
const devKey = "O5HHR6QAIPMS4WIT3QT533IHV5"

func getWithKey(t *testing.T, key string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, baseURL()+"/api/partner", nil)
	req.Header.Set("X-API-Key", key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp
}

func TestPartnerValidKey(t *testing.T) {
	if resp := getWithKey(t, devKey); resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200 with the dev key", resp.StatusCode)
	}
}

func TestPartnerUnknownKey(t *testing.T) {
	if resp := getWithKey(t, "not-a-real-key"); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401 for an unknown key", resp.StatusCode)
	}
}

func metricsURL() string {
	if u := os.Getenv("METRICS_URL"); u != "" {
		return u
	}
	return "http://localhost:19090" // compose maps metrics_listen :9090 to host 19090
}

func TestMetricsExposed(t *testing.T) {
	getWithKey(t, devKey) // at least one allowed request
	resp, err := http.Get(metricsURL() + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	// Exact series name: catches a doubled suffix such as iv_requests_total_total.
	found := false
	for _, line := range strings.Split(string(body), "\n") {
		if strings.HasPrefix(line, "iv_requests_total{") && strings.Contains(line, `outcome="allowed"`) {
			found = true
		}
	}
	if !found {
		t.Fatalf("no iv_requests_total{...outcome=\"allowed\"} series in /metrics:\n%.2000s", body)
	}
	h, err := http.Get(metricsURL() + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_ = h.Body.Close()
	if h.StatusCode != http.StatusOK {
		t.Fatalf("/healthz status %d", h.StatusCode)
	}
}

func TestMetricsNotOnPublicPort(t *testing.T) {
	resp, err := http.Get(baseURL() + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("public /metrics status %d, want 404", resp.StatusCode)
	}
}
