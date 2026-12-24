package valkey

import (
	"context"
	"math"
	"math/rand/v2"
	"net"
	"strconv"
	"strings"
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

	c := NewClient(ln.Addr().String(), Auth{}, nil)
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

var _ limiter.Store = (*Store)(nil)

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

// With the default 5ms store timeout, Allow only sees "deadline exceeded".
// The reason must still come out.
func TestDialErrorReported(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close() // nothing listens here now
	got := make(chan error, 100)
	c := NewClient(addr, Auth{}, func(err error) { got <- err })
	t.Cleanup(func() { _ = c.Close() })
	p := limiter.Policy{Name: "p", Rate: 1, Period: time.Second, Burst: 1}
	if _, err := New(c, 5*time.Millisecond).Allow(context.Background(), "k", p, 1); err == nil {
		t.Fatal("Allow worked without a server")
	}
	select {
	case err := <-got:
		if !strings.Contains(err.Error(), "refused") {
			t.Fatalf("err = %v, want connection refused", err)
		}
	case <-time.After(10 * time.Second): // Windows retries a refused connect for ~2s
		t.Fatal("the dial error was never reported")
	}
}

// A dial that times out (unknown host, firewall) is a failure to report; one
// that is cancelled is only the client shutting down.
func TestDialErrorTimeoutVersusCancel(t *testing.T) {
	expired, stop := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer stop()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for name, tc := range map[string]struct {
		ctx  context.Context
		want int
	}{"timed out": {expired, 1}, "cancelled": {cancelled, 0}} {
		got := 0
		c := NewClient("127.0.0.1:1", Auth{}, func(error) { got++ })
		if _, err := c.Options().Dialer(tc.ctx, "tcp", "127.0.0.1:1"); err == nil {
			t.Fatalf("%s: dial worked", name)
		}
		_ = c.Close()
		if got != tc.want {
			t.Errorf("%s: reported %d times, want %d", name, got, tc.want)
		}
	}
}

// settleAndCheck is shared with the integration test.
func settleAndCheck(t *testing.T, s *Store, key string) {
	t.Helper()
	ctx := t.Context()
	left := func(want int64) {
		t.Helper()
		if d, err := s.Allow(ctx, key, slow, want); err != nil || !d.Allowed || d.Remaining != 0 {
			t.Fatalf("taking the last %d: %+v, %v", want, d, err)
		}
	}
	settle := func(delta int64) {
		t.Helper()
		if err := s.Settle(ctx, key, slow, delta); err != nil {
			t.Fatal(err)
		}
	}
	left(10)
	settle(-7)
	left(7)
	settle(20)
	d, err := s.Allow(ctx, key, slow, 1)
	// 21 hours, less the time that has passed on a real server.
	if err != nil || d.Allowed || d.RetryAfter > 21*time.Hour || d.RetryAfter < 21*time.Hour-time.Minute {
		t.Fatalf("in debt: %+v, %v, want denied for 21 T", d, err)
	}
	settle(-1000)
	left(10)
}

func TestSettle(t *testing.T) {
	s, _ := newStore(t)
	settleAndCheck(t, s, "k")
	if err := s.Settle(t.Context(), "k", limiter.Policy{Name: "bad"}, 1); err == nil {
		t.Error("invalid policy: want error")
	}
}

func TestSettleDebt(t *testing.T) {
	s, mr := newStore(t)
	p, now := limiter.Policy{Name: "p", Rate: 10, Period: time.Second, Burst: 10}, time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	mr.SetTime(now)
	_, _ = s.Allow(t.Context(), "k", p, 10)
	if err := s.Settle(t.Context(), "k", p, 20); err != nil {
		t.Fatal(err)
	}
	if ttl := mr.TTL("iv:{p:k}"); ttl != 3*time.Second {
		t.Errorf("TTL = %v, want 3s", ttl)
	}
	d, err := s.Allow(t.Context(), "k", p, 1)
	if err != nil || d.Allowed || d.RetryAfter != 2100*time.Millisecond {
		t.Fatalf("in debt: %+v, %v, want denied for 21 T", d, err)
	}
	mr.SetTime(now.Add(d.RetryAfter))
	if d, err := s.Allow(t.Context(), "k", p, 1); err != nil || !d.Allowed {
		t.Fatalf("after RetryAfter: %+v, %v", d, err)
	}
}

func TestSettleUnknownKey(t *testing.T) {
	s, mr := newStore(t)
	if err := s.Settle(t.Context(), "k", slow, -7); err != nil {
		t.Fatal(err)
	}
	if mr.Exists("iv:{p:k}") {
		t.Error("a refund created a key")
	}
	_, _ = s.Allow(t.Context(), "k", slow, 5)
	_ = s.Settle(t.Context(), "k", slow, -5)
	mr.FastForward(time.Millisecond)
	if mr.Exists("iv:{p:k}") {
		t.Error("a bucket that is full again was kept")
	}
}

// Settling must leave the same state in Lua as limiter.SettleTAT does in Go.
func TestValkeySettleMatchesGo(t *testing.T) {
	s, mr := newStore(t)
	p := limiter.Policy{Name: "p", Rate: 1000, Period: time.Second, Burst: 50}
	now := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	const seed = 5
	rnd := rand.New(rand.NewPCG(seed, seed))
	for seq := range 1000 {
		key, tat := strconv.Itoa(seq), int64(0)
		for step := range 6 {
			now = now.Add(time.Duration(rnd.Int64N(20_000)) * time.Microsecond)
			mr.SetTime(now)
			if rnd.IntN(2) == 0 {
				cost := rnd.Int64N(60)
				got, err := s.Allow(t.Context(), key, p, cost)
				want, next := limiter.GCRA(tat, now.UnixMicro(), p, cost)
				if err != nil || got != want {
					t.Fatalf("sequence %d, step %d: lua %+v (%v) != go %+v", seq, step, got, err, want)
				}
				tat = next
				continue
			}
			delta := rnd.Int64N(200) - 100
			switch rnd.IntN(20) {
			case 0:
				delta = math.MaxInt64
			case 1:
				delta = math.MinInt64
			}
			if err := s.Settle(t.Context(), key, p, delta); err != nil {
				t.Fatal(err)
			}
			if delta == 0 {
				continue
			}
			tat = limiter.SettleTAT(tat, now.UnixMicro(), p, delta)
			// No key, or a TAT in the past, is a full bucket: the same as now.
			stored := now.UnixMicro()
			if v, err := mr.Get("iv:{p:" + key + "}"); err == nil {
				n, err := strconv.ParseInt(v, 10, 64)
				if err != nil {
					t.Fatalf("delta %d: lua stored %q", delta, v)
				}
				stored = max(stored, n)
			}
			if stored != tat {
				t.Fatalf("sequence %d, step %d, delta %d: lua stored %d, go %d", seq, step, delta, stored, tat)
			}
		}
	}
}

func TestSettleStoreDown(t *testing.T) {
	s, mr := newStore(t)
	mr.Close()
	if err := s.Settle(t.Context(), "k", slow, 5); err == nil {
		t.Error("store down: want error")
	}
}
