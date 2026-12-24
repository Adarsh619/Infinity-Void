// Package limiter holds the Infinity Void rate-limit engine: the policy and
// decision types, the Limiter interface every store implements, and the pure
// GCRA math they share.
package limiter

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"time"
)

// Policy describes one rate limit: Rate requests per Period, allowing bursts
// of up to Burst requests at once.
type Policy struct {
	Name     string
	Rate     int64
	Period   time.Duration
	Burst    int64
	FailOpen bool // admit requests when the store is unavailable
	// Shadow: callers count denials but never enforce them (observe-only).
	// The limiter itself ignores it.
	Shadow bool
}

// nameRe restricts policy names: they become bucket-key namespaces
// (":" "}" NUL would collide) and IETF Structured Field strings.
var nameRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// maxSpanMicros bounds T*(Burst+1), and the debt Settle can leave, so Decision durations fit int64 ns
// (MaxInt64/1000 µs) with headroom, and every TAT the Lua script stores
// stays below 2^53 µs (exact in float64). Deny-path intermediates at the
// extreme can exceed 2^53, costing at most ~1µs of RetryAfter precision.
const maxSpanMicros = math.MaxInt64 / 2000

// Validate reports whether the policy can be enforced exactly.
func (p Policy) Validate() error {
	switch {
	case !nameRe.MatchString(p.Name):
		return fmt.Errorf("policy: name %q must match %s", p.Name, nameRe)
	case p.Rate <= 0:
		return errors.New("policy: rate must be > 0")
	case p.Period <= 0:
		return errors.New("policy: period must be > 0")
	case p.Burst < 1:
		return errors.New("policy: burst must be >= 1")
	case p.EmissionInterval() == 0:
		return errors.New("policy: period/rate must be at least 1µs")
	case p.Burst+1 > maxSpanMicros/p.EmissionInterval():
		return errors.New("policy: burst too large for this rate (period*burst/rate must stay under ~146 years)")
	case p.Period.Microseconds()%p.Rate*100 > p.Period.Microseconds():
		// T is whole µs; the dropped remainder, spread over the period, loosens the real limit.
		return fmt.Errorf("policy: period/rate is not a whole number of µs within 1%% (rate %d per %v)", p.Rate, p.Period)
	}
	return nil
}

// EmissionInterval is T: the time one request "costs", in microseconds.
func (p Policy) EmissionInterval() int64 {
	return p.Period.Microseconds() / p.Rate
}

// Decision is the outcome of one Allow call.
type Decision struct {
	Allowed    bool
	Limit      int64         // the policy's burst size
	Remaining  int64         // requests still allowed right now
	RetryAfter time.Duration // when denied: wait this long before retrying
	ResetAfter time.Duration // time until the bucket is full again
}

// Limiter decides whether a request identified by key may proceed under p.
// cost is the request's weight; values <= 0 count as 1.
type Limiter interface {
	Allow(ctx context.Context, key string, p Policy, cost int64) (Decision, error)
}

// Store is one stage of the limiter: it can also correct an earlier charge.
type Store interface {
	Limiter
	// Settle charges delta more, also beyond the burst, or refunds -delta.
	Settle(ctx context.Context, key string, p Policy, delta int64) error
}
