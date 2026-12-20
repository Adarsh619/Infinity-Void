package headers

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Adarsh619/infinity-void/internal/limiter"
)

func FuzzHeadersWrite(f *testing.F) {
	f.Add(int64(10), int64(1000), int64(10), int64(3), int64(1500), int64(100))
	f.Add(int64(50), int64(1000), int64(100), int64(-1), int64(0), int64(0))
	f.Add(int64(1), int64(3600000), int64(1), int64(0), int64(-5), int64(2100))
	f.Fuzz(func(t *testing.T, rate, periodMs, burst, remaining, resetMs, retryMs int64) {
		p := limiter.Policy{Name: "fz", Rate: rate, Period: time.Duration(periodMs) * time.Millisecond, Burst: burst}
		if p.Validate() != nil {
			return
		}
		d := limiter.Decision{Limit: burst, Remaining: remaining,
			ResetAfter: time.Duration(resetMs) * time.Millisecond, RetryAfter: time.Duration(retryMs) * time.Millisecond}
		for _, mode := range []Mode{Legacy, IETF, Both, None} {
			h := http.Header{}
			Write(h, mode, p, d)
			checkInts(t, h)
			rec := httptest.NewRecorder()
			WriteTooMany(rec, mode, p, d)
			checkInts(t, rec.Header())
			if _, err := strconv.ParseInt(rec.Header().Get("Retry-After"), 10, 64); err != nil {
				t.Fatalf("Retry-After %q: %v", rec.Header().Get("Retry-After"), err)
			}
		}
	})
}

// checkInts asserts every integer-valued field the headers carry parses.
func checkInts(t *testing.T, h http.Header) {
	t.Helper()
	for _, k := range []string{"X-RateLimit-Limit", "X-RateLimit-Remaining", "X-RateLimit-Reset"} {
		if v := h.Get(k); v != "" {
			if _, err := strconv.ParseInt(v, 10, 64); err != nil {
				t.Fatalf("%s = %q", k, v)
			}
		}
	}
	for _, k := range []string{"RateLimit", "RateLimit-Policy"} {
		v := h.Get(k)
		if v == "" {
			continue
		}
		parts := strings.Split(v, ";")
		if parts[0] != `"fz"` {
			t.Fatalf("%s = %q, want the quoted policy name first", k, v)
		}
		for _, kv := range parts[1:] {
			_, n, _ := strings.Cut(kv, "=")
			if _, err := strconv.ParseInt(n, 10, 64); err != nil {
				t.Fatalf("%s = %q: param %q not an integer", k, v, kv)
			}
		}
	}
}
