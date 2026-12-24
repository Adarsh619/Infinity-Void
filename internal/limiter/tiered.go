package limiter

import (
	"context"
	"time"
)

// Tiered chains a cheap per-node Local limiter with a shared Global one.
// A local deny is final; otherwise the global store decides. When the
// global store fails, the policy's FailOpen setting decides instead.
type Tiered struct {
	Local, Global Store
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
	// A denial costs 1 here, which slows a flood down. The rest is given back,
	// or a few retries of a large request would lock this node. A global stage
	// that answered too late may have counted it all: taking that back blindly
	// could erase the charges of others.
	if cost > 1 && (err != nil && !p.FailOpen || err == nil && !d.Allowed) {
		_ = t.Local.Settle(ctx, key, p, 1-cost) // fails only for a policy that Allow has refused
	}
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

// Settle replaces the reservation that Allow admitted with decision d by the
// actual cost. It returns an error if the Global stage may not have counted it.
func (t *Tiered) Settle(ctx context.Context, key string, p Policy, reserved, actual int64, d Decision) error {
	actual = max(actual, 0)
	delta := actual - NormalizeCost(p, reserved)
	if err := t.Local.Settle(ctx, key, p, delta); err != nil {
		return err
	}
	if d.Remaining == -1 {
		// The global stage failed, so it may not have counted the reservation.
		delta = actual
	}
	err := t.Global.Settle(ctx, key, p, delta)
	if err != nil && t.OnStoreError != nil {
		t.OnStoreError(err)
	}
	return err
}
