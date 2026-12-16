package limiter

import (
	"context"
	"time"
)

// Tiered chains a cheap per-node Local limiter with a shared Global one.
// A local deny is final; otherwise the global store decides. When the
// global store fails, the policy's FailOpen setting decides instead.
type Tiered struct {
	Local, Global Limiter
	// OnStoreError, if set, is called with every Global error (for metrics/logs).
	OnStoreError func(error)
}

// Allow implements Limiter. It returns an error only if the Local stage fails.
func (t *Tiered) Allow(ctx context.Context, key string, p Policy, cost int64) (Decision, error) {
	d, err := t.Local.Allow(ctx, key, p, cost)
	if err != nil || !d.Allowed {
		return d, err
	}

	d, err = t.Global.Allow(ctx, key, p, cost)
	if err == nil {
		return d, nil
	}
	if t.OnStoreError != nil {
		t.OnStoreError(err)
	}
	if p.FailOpen {
		return Decision{Allowed: true, Limit: p.Burst, Remaining: -1}, nil // -1: unknown
	}
	// Remaining -1: counters are unknown while the store is down.
	return Decision{Allowed: false, Limit: p.Burst, Remaining: -1, RetryAfter: time.Second}, nil
}
