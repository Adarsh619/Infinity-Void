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
	WriteTooMany(rec, limiter.Decision{Allowed: false, Limit: 10, RetryAfter: 100 * time.Millisecond, ResetAfter: time.Second})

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
	WriteTooMany(rec, limiter.Decision{Limit: 10, Remaining: -1, RetryAfter: time.Second})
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
	WriteTooMany(rec, limiter.Decision{RetryAfter: 2100 * time.Millisecond})
	if got := rec.Header().Get("Retry-After"); got != "3" {
		t.Fatalf("Retry-After = %q, want 3", got)
	}
}
