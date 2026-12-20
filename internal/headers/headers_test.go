package headers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Adarsh619/infinity-void/internal/limiter"
)

func TestWriteLegacy(t *testing.T) {
	h := http.Header{}
	WriteLegacy(h, limiter.Decision{Allowed: true, Limit: 10, Remaining: 3, ResetAfter: 1500 * time.Millisecond})
	want := map[string]string{
		"X-RateLimit-Limit":     "10",
		"X-RateLimit-Remaining": "3",
		"X-RateLimit-Reset":     "2", // ceil(1.5s)
	}
	for k, v := range want {
		if got := h.Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
}

// Remaining -1 means "unknown" (fail-open): send no counters rather than lie.
func TestWriteLegacyUnknownRemaining(t *testing.T) {
	h := http.Header{}
	WriteLegacy(h, limiter.Decision{Allowed: true, Limit: 10, Remaining: -1})
	if len(h) != 0 {
		t.Fatalf("headers = %v, want none", h)
	}
}

func TestWriteTooMany(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteTooMany(rec, Legacy, echoPolicy, limiter.Decision{Allowed: false, Limit: 10, RetryAfter: 100 * time.Millisecond, ResetAfter: time.Second})

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	if got := rec.Header().Get("Retry-After"); got != "1" {
		t.Fatalf("Retry-After = %q, want 1 (ceil, min 1)", got)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q", ct)
	}
	var body struct {
		Error       string `json:"error"`
		RetryAfterS int64  `json:"retry_after_s"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q: %v", rec.Body.String(), err)
	}
	if body.Error != "rate_limited" || body.RetryAfterS != 1 {
		t.Fatalf("body = %+v", body)
	}
	if rec.Header().Get("X-RateLimit-Remaining") != "0" {
		t.Fatalf("X-RateLimit-Remaining = %q, want 0", rec.Header().Get("X-RateLimit-Remaining"))
	}
}

// Fail-closed denial (store down): Retry-After only, no fake counters.
func TestWriteTooManyUnknownCounters(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteTooMany(rec, Legacy, echoPolicy, limiter.Decision{Limit: 10, Remaining: -1, RetryAfter: time.Second})
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "1" {
		t.Fatalf("status=%d Retry-After=%q", rec.Code, rec.Header().Get("Retry-After"))
	}
	for _, k := range []string{"X-RateLimit-Limit", "X-RateLimit-Remaining", "X-RateLimit-Reset"} {
		if v := rec.Header().Get(k); v != "" {
			t.Fatalf("%s = %q, want absent", k, v)
		}
	}
}

func TestWriteTooManyRoundsUp(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteTooMany(rec, Legacy, echoPolicy, limiter.Decision{RetryAfter: 2100 * time.Millisecond})
	if got := rec.Header().Get("Retry-After"); got != "3" {
		t.Fatalf("Retry-After = %q, want 3", got)
	}
}

var echoPolicy = limiter.Policy{Name: "echo-per-ip", Rate: 10, Period: time.Second, Burst: 10}

func TestIETFAllowed(t *testing.T) {
	h := http.Header{}
	Write(h, IETF, echoPolicy, limiter.Decision{Allowed: true, Limit: 10, Remaining: 3, ResetAfter: 1500 * time.Millisecond})
	if got := h.Get("RateLimit-Policy"); got != `"echo-per-ip";q=10;w=1` {
		t.Errorf("RateLimit-Policy = %q", got)
	}
	if got := h.Get("RateLimit"); got != `"echo-per-ip";a=3;w=2` {
		t.Errorf("RateLimit = %q", got)
	}
}

func TestIETFTooMany(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteTooMany(rec, IETF, echoPolicy, limiter.Decision{Limit: 10, Remaining: 0, RetryAfter: 300 * time.Millisecond, ResetAfter: time.Second})
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "1" {
		t.Fatalf("status=%d Retry-After=%q", rec.Code, rec.Header().Get("Retry-After"))
	}
	if got := rec.Header().Get("RateLimit"); got != `"echo-per-ip";a=0;w=1` {
		t.Errorf("RateLimit = %q", got)
	}
	if rec.Header().Get("X-RateLimit-Limit") != "" {
		t.Error("ietf mode must not send X-RateLimit-*")
	}
}

func TestHeaderModes(t *testing.T) {
	d := limiter.Decision{Allowed: true, Limit: 10, Remaining: 3, ResetAfter: time.Second}
	for _, tc := range []struct {
		mode                 Mode
		legacy, ietf, policy bool
	}{
		{Legacy, true, false, false},
		{IETF, false, true, true},
		{Both, true, true, true},
		{None, false, false, false},
	} {
		h := http.Header{}
		Write(h, tc.mode, echoPolicy, d)
		got := [3]bool{h.Get("X-RateLimit-Limit") != "", h.Get("RateLimit") != "", h.Get("RateLimit-Policy") != ""}
		if got != [3]bool{tc.legacy, tc.ietf, tc.policy} {
			t.Errorf("mode %s: legacy/ietf/policy present = %v", tc.mode, got)
		}
	}
}

func TestIETFUnknownCounters(t *testing.T) {
	h := http.Header{}
	Write(h, Both, echoPolicy, limiter.Decision{Allowed: true, Limit: 10, Remaining: -1})
	if len(h) != 0 {
		t.Fatalf("headers = %v, want none", h)
	}
}

func TestPolicyPeriodRoundsUp(t *testing.T) {
	h := http.Header{}
	p := echoPolicy
	p.Period = 1500 * time.Millisecond
	Write(h, IETF, p, limiter.Decision{Allowed: true, Limit: 10, Remaining: 3})
	if got := h.Get("RateLimit-Policy"); got != `"echo-per-ip";q=10;w=2` {
		t.Errorf("RateLimit-Policy = %q", got)
	}
}

// Quota is the bucket size (Burst), and w the time to refill it, so a <= q holds.
func TestIETFQuotaIsBurst(t *testing.T) {
	h := http.Header{}
	p := limiter.Policy{Name: "preauth-ip", Rate: 50, Period: time.Second, Burst: 100}
	Write(h, IETF, p, limiter.Decision{Allowed: true, Limit: 100, Remaining: 99, ResetAfter: 20 * time.Millisecond})
	if got := h.Get("RateLimit-Policy"); got != `"preauth-ip";q=100;w=2` {
		t.Errorf("RateLimit-Policy = %q", got)
	}
	if got := h.Get("RateLimit"); got != `"preauth-ip";a=99;w=1` {
		t.Errorf("RateLimit = %q", got)
	}
}
