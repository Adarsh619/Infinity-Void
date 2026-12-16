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
