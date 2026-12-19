package valkey

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/Adarsh619/infinity-void/internal/limiter"
)

// 1 request per hour with burst 10: no refill can happen during a test run.
var slow = limiter.Policy{Name: "p", Rate: 1, Period: time.Hour, Burst: 10}

func newStore(t *testing.T) (*Store, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	c := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = c.Close() })
	return New(c, time.Second), mr
}

// burstThenDeny is shared with the integration test.
func burstThenDeny(t *testing.T, s *Store, key string) {
	t.Helper()
	ctx := context.Background()
	for i := range 10 {
		d, err := s.Allow(ctx, key, slow, 1)
		if err != nil || !d.Allowed {
			t.Fatalf("request %d: allowed=%v err=%v, want allowed", i+1, d.Allowed, err)
		}
		if want := int64(9 - i); d.Remaining != want {
			t.Fatalf("request %d: Remaining = %d, want %d", i+1, d.Remaining, want)
		}
	}
	d, err := s.Allow(ctx, key, slow, 1)
	if err != nil || d.Allowed {
		t.Fatalf("11th: allowed=%v err=%v, want denied", d.Allowed, err)
	}
	if d.RetryAfter <= 0 || d.Limit != 10 {
		t.Fatalf("11th: RetryAfter=%v Limit=%d, want >0 and 10", d.RetryAfter, d.Limit)
	}
}

func TestValkeyBurst(t *testing.T) {
	s, _ := newStore(t)
	burstThenDeny(t, s, "k")
}

func TestValkeyKeyFormatAndTTL(t *testing.T) {
	s, mr := newStore(t)
	if _, err := s.Allow(context.Background(), "k", slow, 1); err != nil {
		t.Fatal(err)
	}
	if !mr.Exists("iv:{p:k}") {
		t.Fatalf("key iv:{p:k} missing; keys = %v", mr.Keys())
	}
	if ttl := mr.TTL("iv:{p:k}"); ttl <= 0 {
		t.Fatalf("TTL = %v, want > 0", ttl)
	}
}

// A huge cost must be denied without touching stored state (mirrors GCRA).
func TestValkeyHugeCostDenied(t *testing.T) {
	s, mr := newStore(t)
	d, err := s.Allow(context.Background(), "k", slow, 9_300_000_000_000)
	if err != nil || d.Allowed {
		t.Fatalf("allowed=%v err=%v, want denied", d.Allowed, err)
	}
	if mr.Exists("iv:{p:k}") {
		t.Fatal("denied request wrote state")
	}
}

func TestValkeyInvalidPolicy(t *testing.T) {
	s, _ := newStore(t)
	if _, err := s.Allow(context.Background(), "k", limiter.Policy{Name: "bad"}, 1); err == nil {
		t.Fatal("invalid policy: want error")
	}
}

func TestValkeyStoreDown(t *testing.T) {
	mr := miniredis.RunT(t)
	addr := mr.Addr()
	mr.Close() // nothing listens on addr any more
	c := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { _ = c.Close() })
	s := New(c, 5*time.Millisecond)

	start := time.Now()
	_, err := s.Allow(context.Background(), "k", slow, 1)
	if err == nil {
		t.Fatal("store down: want error")
	}
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Fatalf("store down: took %v, want < 50ms", elapsed)
	}
}

// A server that accepts connections but never answers (paused, overloaded,
// network blackhole) must still be cut off by the store timeout.
func TestValkeyStoreHangs(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = conn.Close() }) // hold it open, never reply
		}
	}()

	c := NewClient(ln.Addr().String())
	t.Cleanup(func() { _ = c.Close() })
	s := New(c, 5*time.Millisecond)

	start := time.Now()
	if _, err := s.Allow(context.Background(), "k", slow, 1); err == nil {
		t.Fatal("hung store: want error")
	}
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Fatalf("hung store: took %v, want < 50ms", elapsed)
	}
}

var _ limiter.Limiter = (*Store)(nil)

// The Lua script must make exactly the decisions limiter.GCRA makes, and its
// key TTL must equal ResetAfter (to the ms the PX option can express).
func TestValkeyMatchesGo(t *testing.T) {
	s, mr := newStore(t)
	p := limiter.Policy{Name: "p", Rate: 10, Period: time.Second, Burst: 5}
	base := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	steps := []struct {
		at   time.Duration
		cost int64
	}{{0, 1}, {0, 2}, {0, 3}, {50 * time.Millisecond, 1}, {150 * time.Millisecond, 1}, {150 * time.Millisecond, 9}, {time.Second, 1}}
	var tat int64
	for i, st := range steps {
		now := base.Add(st.at)
		mr.SetTime(now)
		got, err := s.Allow(context.Background(), "k", p, st.cost)
		if err != nil {
			t.Fatal(err)
		}
		want, next := limiter.GCRA(tat, now.UnixMicro(), p, st.cost)
		tat = next
		if got != want {
			t.Fatalf("step %d: lua %+v != go %+v", i, got, want)
		}
		if got.Allowed {
			if ttl := mr.TTL("iv:{p:k}"); ttl < want.ResetAfter || ttl > want.ResetAfter+time.Millisecond {
				t.Fatalf("step %d: TTL %v, want ~%v", i, ttl, want.ResetAfter)
			}
		}
	}
}
