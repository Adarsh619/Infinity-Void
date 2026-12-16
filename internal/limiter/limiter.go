// Package limiter holds the Infinity Void rate-limit engine: the policy and
// decision types, the Limiter interface every store implements, and the pure
// GCRA math they share.
package limiter

import (
	"context"
	"errors"
	"math"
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
}

// Validate reports whether the policy can be enforced.
func (p Policy) Validate() error {
	switch {
	case p.Name == "":
		return errors.New("policy: name is required")
	case p.Rate <= 0:
		return errors.New("policy: rate must be > 0")
	case p.Period <= 0:
		return errors.New("policy: period must be > 0")
	case p.Burst < 1:
		return errors.New("policy: burst must be >= 1")
	case p.emissionInterval() == 0:
		return errors.New("policy: period/rate must be at least 1µs")
	case p.Burst+1 > math.MaxInt64/2/p.emissionInterval():
		// GCRA computes T*(Burst+1) and adds it to a timestamp; keep both far from overflow.
		return errors.New("policy: burst too large for this rate")
	}
	return nil
}

// emissionInterval is T: the time one request "costs", in microseconds.
func (p Policy) emissionInterval() int64 {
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
