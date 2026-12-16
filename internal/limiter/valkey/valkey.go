// Package valkey is the global stage of the limiter: GCRA state shared by all
// gateway nodes, updated atomically by one Lua script per decision.
package valkey

import (
	"context"
	_ "embed"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/Adarsh619/infinity-void/internal/limiter"
)

//go:embed gcra.lua
var gcraLua string

// Store implements limiter.Limiter on Valkey (or any Redis-compatible server).
type Store struct {
	client  redis.UniversalClient
	timeout time.Duration
	script  *redis.Script
}

// NewClient returns a client for addr that the Store's timeout can bound.
// ContextTimeoutEnabled makes socket reads/writes honour the per-call context
// deadline; without it a server that accepts but never answers blocks each
// call until ReadTimeout (seconds), not the Store timeout.
func NewClient(addr string) *redis.Client {
	return redis.NewClient(&redis.Options{Addr: addr, ContextTimeoutEnabled: true})
}

// New returns a Store. Every Allow call is bounded by timeout, provided the
// client has ContextTimeoutEnabled set (use NewClient).
func New(c redis.UniversalClient, timeout time.Duration) *Store {
	return &Store{client: c, timeout: timeout, script: redis.NewScript(gcraLua)}
}

// Allow implements limiter.Limiter. Store failures and timeouts are returned
// as errors; the caller (limiter.Tiered) applies the policy's fail mode.
func (s *Store) Allow(ctx context.Context, key string, p limiter.Policy, cost int64) (limiter.Decision, error) {
	if err := p.Validate(); err != nil {
		return limiter.Decision{}, err
	}
	t := p.EmissionInterval()
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	// The {…} hash tag pins each bucket to one cluster slot.
	k := fmt.Sprintf("iv:{%s:%s}", p.Name, key)
	res, err := s.script.Run(ctx, s.client, []string{k}, t, t*p.Burst, limiter.NormalizeCost(p, cost)).Int64Slice()
	if err != nil {
		return limiter.Decision{}, fmt.Errorf("valkey gcra: %w", err)
	}
	if len(res) != 4 {
		return limiter.Decision{}, fmt.Errorf("valkey gcra: unexpected reply %v", res)
	}
	return limiter.Decision{
		Allowed:    res[0] == 1,
		Limit:      p.Burst,
		Remaining:  res[1],
		RetryAfter: time.Duration(res[2]) * time.Microsecond,
		ResetAfter: time.Duration(res[3]) * time.Microsecond,
	}, nil
}
