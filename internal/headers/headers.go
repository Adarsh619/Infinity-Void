// Package headers turns limiter decisions into HTTP response headers and the
// 429 response body.
package headers

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/Adarsh619/infinity-void/internal/limiter"
)

// WriteLegacy sets X-RateLimit-Limit/Remaining/Reset (Reset in whole seconds,
// rounded up). A negative Remaining means "unknown" (store down, fail-open):
// no headers are written rather than wrong ones.
func WriteLegacy(h http.Header, d limiter.Decision) {
	if d.Remaining < 0 {
		return
	}
	h.Set("X-RateLimit-Limit", strconv.FormatInt(d.Limit, 10))
	h.Set("X-RateLimit-Remaining", strconv.FormatInt(d.Remaining, 10))
	h.Set("X-RateLimit-Reset", strconv.FormatInt(ceilSeconds(d.ResetAfter), 10))
}

// WriteTooMany writes a 429 with Retry-After (seconds, rounded up, at least 1),
// the legacy headers and a JSON body {"error":"rate_limited","retry_after_s":N}.
func WriteTooMany(w http.ResponseWriter, d limiter.Decision) {
	retry := max(ceilSeconds(d.RetryAfter), 1)
	h := w.Header()
	WriteLegacy(h, d)
	h.Set("Retry-After", strconv.FormatInt(retry, 10))
	h.Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusTooManyRequests)
	_ = json.NewEncoder(w).Encode(struct {
		Error       string `json:"error"`
		RetryAfterS int64  `json:"retry_after_s"`
	}{"rate_limited", retry})
}

func ceilSeconds(d time.Duration) int64 {
	return int64((d + time.Second - 1) / time.Second)
}
