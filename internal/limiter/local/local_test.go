package local

import (
	"context"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Adarsh619/infinity-void/internal/limiter"
)

// fakeClock lets tests freeze and advance time; safe for concurrent reads.
type fakeClock struct{ us atomic.Int64 }

func newFakeClock() *fakeClock {
	c := &fakeClock{}
	c.us.Store(time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC).UnixMicro())
	return c
}
func (c *fakeClock) Now() time.Time          { return time.UnixMicro(c.us.Load()) }
func (c *fakeClock) Advance(d time.Duration) { c.us.Add(d.Microseconds()) }
func policy(burst int64) limiter.Policy {
	return limiter.Policy{Name: "p", Rate: 10, Period: time.Second, Burst: burst}
}

func TestLocalBurst(t *testing.T) {
	l := New(newFakeClock().Now)
	ctx := context.Background()
	for i := range 10 {
		d, err := l.Allow(ctx, "k", policy(10), 1)
		if err != nil || !d.Allowed {
			t.Fatalf("request %d: allowed=%v err=%v, want allowed", i+1, d.Allowed, err)
		}
	}
	d, err := l.Allow(ctx, "k", policy(10), 1)
	if err != nil || d.Allowed {
		t.Fatalf("11th: allowed=%v err=%v, want denied", d.Allowed, err)
	}
	if d.RetryAfter != 100*time.Millisecond {
		t.Fatalf("RetryAfter = %v, want 100ms", d.RetryAfter)
	}
}

func TestLocalKeysIndependent(t *testing.T) {
	l := New(newFakeClock().Now)
	ctx := context.Background()
	for range 10 {
		_, _ = l.Allow(ctx, "a", policy(10), 1)
	}
	if d, _ := l.Allow(ctx, "a", policy(10), 1); d.Allowed {
		t.Fatal(`key "a" not exhausted`)
	}
	if d, _ := l.Allow(ctx, "b", policy(10), 1); !d.Allowed {
		t.Fatal(`key "b" denied, want its own bucket`)
	}
}

// Same key under two policies must not share state.
func TestLocalPoliciesIndependent(t *testing.T) {
	l := New(newFakeClock().Now)
	ctx := context.Background()
	other := policy(1)
	other.Name = "other"
	_, _ = l.Allow(ctx, "k", other, 1)
	if d, _ := l.Allow(ctx, "k", other, 1); d.Allowed {
		t.Fatal(`policy "other" not exhausted`)
	}
	if d, _ := l.Allow(ctx, "k", policy(1), 1); !d.Allowed {
		t.Fatal(`policy "p" denied, want its own bucket`)
	}
}

func TestLocalConcurrent(t *testing.T) {
	l := New(newFakeClock().Now) // frozen clock: no refill during the test
	var allowed atomic.Int64
	var wg sync.WaitGroup
	for range 100 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if d, err := l.Allow(context.Background(), "hot", policy(50), 1); err == nil && d.Allowed {
				allowed.Add(1)
			}
		}()
	}
	wg.Wait()
	if got := allowed.Load(); got != 50 {
		t.Fatalf("allowed = %d, want exactly 50", got)
	}
}

func TestLocalSweep(t *testing.T) {
	clock := newFakeClock()
	l := New(clock.Now)
	ctx := context.Background()
	for i := range 1000 {
		_, _ = l.Allow(ctx, strconv.Itoa(i), policy(10), 1)
	}
	if l.Len() != 1000 {
		t.Fatalf("Len = %d, want 1000", l.Len())
	}
	if n := l.Sweep(); n != 0 {
		t.Fatalf("Sweep before refill removed %d, want 0", n)
	}
	clock.Advance(time.Second)
	if n := l.Sweep(); n != 1000 {
		t.Fatalf("Sweep removed %d, want 1000", n)
	}
	if l.Len() != 0 {
		t.Fatalf("Len after sweep = %d, want 0", l.Len())
	}
}

func TestLocalInvalidPolicy(t *testing.T) {
	l := New(nil)
	if _, err := l.Allow(context.Background(), "k", limiter.Policy{Name: "bad"}, 1); err == nil {
		t.Fatal("invalid policy: want error")
	}
}

var _ limiter.Store = (*Local)(nil) // compile-time interface check

func TestSweepEvery(t *testing.T) {
	l := New(nil)
	p := limiter.Policy{Name: "p", Rate: 1000, Period: time.Second, Burst: 1} // full again after 1ms
	if _, err := l.Allow(context.Background(), "k", p, 1); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { l.SweepEvery(ctx, 5*time.Millisecond); close(done) }()
	keys := func() (n int) {
		for i := range l.shards {
			l.shards[i].mu.Lock()
			n += len(l.shards[i].tats)
			l.shards[i].mu.Unlock()
		}
		return n
	}
	for deadline := time.Now().Add(2 * time.Second); keys() > 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("idle key was never swept")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("SweepEvery did not stop with its context")
	}
}

func TestSettleDebt(t *testing.T) {
	clock := newFakeClock()
	l, ctx, p := New(clock.Now), t.Context(), policy(10) // T = 100ms
	if d, _ := l.Allow(ctx, "k", p, 10); !d.Allowed {
		t.Fatal("burst denied")
	}
	if err := l.Settle(ctx, "k", p, 20); err != nil {
		t.Fatal(err)
	}
	d, _ := l.Allow(ctx, "k", p, 1)
	if d.Allowed || d.RetryAfter != 2100*time.Millisecond {
		t.Fatalf("in debt: %+v, want denied for 21 T", d)
	}
	clock.Advance(d.RetryAfter)
	if d, _ := l.Allow(ctx, "k", p, 1); !d.Allowed {
		t.Fatalf("after RetryAfter: %+v", d)
	}
}

func TestSettleRefund(t *testing.T) {
	l, ctx, p := New(newFakeClock().Now), t.Context(), policy(10)
	_, _ = l.Allow(ctx, "k", p, 10)
	if err := l.Settle(ctx, "k", p, -7); err != nil {
		t.Fatal(err)
	}
	if d, _ := l.Allow(ctx, "k", p, 7); !d.Allowed || d.Remaining != 0 {
		t.Fatalf("7 after a refund of 7: %+v", d)
	}
	if d, _ := l.Allow(ctx, "k", p, 1); d.Allowed {
		t.Fatal("an 8th passed")
	}
}

// Keys must not pile up in memory because of refunds.
func TestSettleUnknownKey(t *testing.T) {
	l, ctx, p := New(newFakeClock().Now), t.Context(), policy(10)
	_ = l.Settle(ctx, "k", p, -7)
	if l.Len() != 0 {
		t.Error("a refund created a key")
	}
	_, _ = l.Allow(ctx, "k", p, 5)
	_ = l.Settle(ctx, "k", p, -5)
	if l.Len() != 0 {
		t.Error("a bucket that is full again was kept")
	}
	if err := l.Settle(ctx, "k", limiter.Policy{Name: "bad"}, 1); err == nil {
		t.Error("invalid policy: want error")
	}
}

func TestSettleConcurrent(t *testing.T) {
	l, p := New(newFakeClock().Now), policy(1000) // frozen clock: no refill
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() {
			if d, err := l.Allow(t.Context(), "hot", p, 3); err != nil || !d.Allowed {
				t.Errorf("allowed=%v err=%v", d.Allowed, err)
			}
			_ = l.Settle(t.Context(), "hot", p, 2)
		})
	}
	wg.Wait()
	if d, _ := l.Allow(t.Context(), "hot", p, 1); d.Remaining != 499 {
		t.Fatalf("Remaining = %d, want 499 after 100 x 5 and 1", d.Remaining)
	}
}
