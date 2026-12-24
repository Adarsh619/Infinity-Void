// Package local is an in-memory GCRA limiter for one gateway node. It is the
// first, cheap stage of the tiered limiter: it absorbs bursts without a
// network round trip.
package local

import (
	"context"
	"hash/fnv"
	"sync"
	"time"

	"github.com/Adarsh619/infinity-void/internal/limiter"
)

const shardCount = 64 // spreads lock contention across hot keys

type shard struct {
	mu   sync.Mutex
	tats map[string]int64 // map key -> theoretical arrival time (µs)
}

// Local stores GCRA state in sharded maps guarded by mutexes.
// Call Sweep periodically to drop idle keys.
type Local struct {
	now    func() time.Time
	shards [shardCount]shard
}

// New returns an empty limiter. A nil now uses time.Now.
func New(now func() time.Time) *Local {
	if now == nil {
		now = time.Now
	}
	l := &Local{now: now}
	for i := range l.shards {
		l.shards[i].tats = make(map[string]int64)
	}
	return l
}

// Allow implements limiter.Limiter.
func (l *Local) Allow(_ context.Context, key string, p limiter.Policy, cost int64) (limiter.Decision, error) {
	if err := p.Validate(); err != nil {
		return limiter.Decision{}, err
	}
	k := p.Name + "\x00" + key
	s := l.shardFor(k)
	now := l.now().UnixMicro()

	s.mu.Lock()
	defer s.mu.Unlock()
	d, tat := limiter.GCRA(s.tats[k], now, p, cost)
	if d.Allowed {
		s.tats[k] = tat
	}
	return d, nil
}

// Settle implements limiter.Store.
func (l *Local) Settle(_ context.Context, key string, p limiter.Policy, delta int64) error {
	if err := p.Validate(); err != nil {
		return err
	}
	k := p.Name + "\x00" + key
	s := l.shardFor(k)
	now := l.now().UnixMicro()

	s.mu.Lock()
	defer s.mu.Unlock()
	if tat := limiter.SettleTAT(s.tats[k], now, p, delta); tat > now {
		s.tats[k] = tat
	} else {
		delete(s.tats, k) // full again, so like an unseen key
	}
	return nil
}

// Sweep removes keys whose bucket is full again (tat <= now) and returns
// how many it removed. Such keys behave exactly like unseen keys.
func (l *Local) Sweep() int {
	now := l.now().UnixMicro()
	removed := 0
	for i := range l.shards {
		s := &l.shards[i]
		s.mu.Lock()
		for k, tat := range s.tats {
			if tat <= now {
				delete(s.tats, k)
				removed++
			}
		}
		s.mu.Unlock()
	}
	return removed
}

// Len returns the number of tracked keys.
func (l *Local) Len() int {
	n := 0
	for i := range l.shards {
		s := &l.shards[i]
		s.mu.Lock()
		n += len(s.tats)
		s.mu.Unlock()
	}
	return n
}

func (l *Local) shardFor(k string) *shard {
	h := fnv.New32a()
	_, _ = h.Write([]byte(k))
	return &l.shards[h.Sum32()%shardCount]
}

// SweepEvery runs Sweep at each interval until ctx ends. Without it, every
// key ever seen stays in memory.
func (l *Local) SweepEvery(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			l.Sweep()
		}
	}
}
