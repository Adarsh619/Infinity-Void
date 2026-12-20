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

// Mode selects which rate-limit headers are sent (config rate_limit_headers).
type Mode string

const (
	Legacy Mode = "legacy" // X-RateLimit-Limit/Remaining/Reset
	IETF   Mode = "ietf"   // RateLimit + RateLimit-Policy (draft-ietf-httpapi-ratelimit-headers-12)
	Both   Mode = "both"
	None   Mode = "none" // a 429 still carries Retry-After
)

// Write sets the headers mode asks for. Remaining < 0 (counters unknown)
// writes nothing.
func Write(h http.Header, mode Mode, p limiter.Policy, d limiter.Decision) {
	if d.Remaining < 0 {
		return
	}
	if mode == Legacy || mode == Both {
		WriteLegacy(h, d)
	}
	if mode == IETF || mode == Both {
		// Policy names are restricted to [A-Za-z0-9_.-], so quoting needs no escaping.
		name := `"` + p.Name + `"`
		// Quota is the bucket (Burst); w is the time to refill it from empty, so a <= q.
		// Validate caps (Burst+1)*EmissionInterval, so this cannot overflow.
		window := time.Duration(p.Burst*p.EmissionInterval()) * time.Microsecond
		h.Set("RateLimit-Policy", name+";q="+strconv.FormatInt(p.Burst, 10)+";w="+strconv.FormatInt(ceilSeconds(window), 10))
		h.Set("RateLimit", name+";a="+strconv.FormatInt(d.Remaining, 10)+";w="+strconv.FormatInt(ceilSeconds(d.ResetAfter), 10))
	}
}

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
// the headers mode asks for and a JSON body {"error":"rate_limited","retry_after_s":N}.
func WriteTooMany(w http.ResponseWriter, mode Mode, p limiter.Policy, d limiter.Decision) {
	retry := max(ceilSeconds(d.RetryAfter), 1)
	h := w.Header()
	Write(h, mode, p, d)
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
