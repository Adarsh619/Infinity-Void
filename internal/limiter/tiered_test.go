package limiter

import (
	"context"
	"errors"
	"testing"
	"time"
)

// fakeLimiter returns a fixed decision/error and counts calls.
type fakeLimiter struct {
	d     Decision
	err   error
	calls int
}

func (f *fakeLimiter) Allow(context.Context, string, Policy, int64) (Decision, error) {
	f.calls++
	return f.d, f.err
}

var errStore = errors.New("store down")

func TestTieredLocalDenyShortCircuits(t *testing.T) {
	local := &fakeLimiter{d: Decision{Allowed: false, RetryAfter: time.Second}}
	global := &fakeLimiter{d: Decision{Allowed: true}}
	d, err := (&Tiered{Local: local, Global: global}).Allow(context.Background(), "k", testPolicy, 1)
	if err != nil || d.Allowed {
		t.Fatalf("allowed=%v err=%v, want local deny", d.Allowed, err)
	}
	if global.calls != 0 {
		t.Fatalf("global called %d times, want 0", global.calls)
	}
}

func TestTieredGlobalDeny(t *testing.T) {
	local := &fakeLimiter{d: Decision{Allowed: true}}
	global := &fakeLimiter{d: Decision{Allowed: false, RetryAfter: 2 * time.Second}}
	d, err := (&Tiered{Local: local, Global: global}).Allow(context.Background(), "k", testPolicy, 1)
	if err != nil || d.Allowed || d.RetryAfter != 2*time.Second {
		t.Fatalf("got %+v err=%v, want global deny with RetryAfter 2s", d, err)
	}
}

func TestTieredGlobalAllow(t *testing.T) {
	local := &fakeLimiter{d: Decision{Allowed: true, Remaining: 9}}
	global := &fakeLimiter{d: Decision{Allowed: true, Remaining: 3}}
	d, err := (&Tiered{Local: local, Global: global}).Allow(context.Background(), "k", testPolicy, 1)
	if err != nil || !d.Allowed || d.Remaining != 3 {
		t.Fatalf("got %+v err=%v, want the global decision", d, err)
	}
}

func TestTieredFailOpen(t *testing.T) {
	p := testPolicy
	p.FailOpen = true
	var reported error
	tr := &Tiered{
		Local:        &fakeLimiter{d: Decision{Allowed: true}},
		Global:       &fakeLimiter{err: errStore},
		OnStoreError: func(err error) { reported = err },
	}
	d, err := tr.Allow(context.Background(), "k", p, 1)
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if want := (Decision{Allowed: true, Limit: p.Burst, Remaining: -1}); d != want {
		t.Fatalf("got %+v, want %+v", d, want)
	}
	if !errors.Is(reported, errStore) {
		t.Fatalf("OnStoreError got %v, want %v", reported, errStore)
	}
}

func TestTieredFailClosed(t *testing.T) {
	p := testPolicy
	p.FailOpen = false
	tr := &Tiered{Local: &fakeLimiter{d: Decision{Allowed: true}}, Global: &fakeLimiter{err: errStore}}
	d, err := tr.Allow(context.Background(), "k", p, 1) // nil OnStoreError must not panic
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	// Remaining -1 = counters unknown (store down), so no fake X-RateLimit-* values are sent.
	if want := (Decision{Allowed: false, Limit: p.Burst, Remaining: -1, RetryAfter: time.Second}); d != want {
		t.Fatalf("got %+v, want %+v", d, want)
	}
}

func TestTieredLocalErrorReturned(t *testing.T) {
	tr := &Tiered{Local: &fakeLimiter{err: errStore}, Global: &fakeLimiter{}}
	if _, err := tr.Allow(context.Background(), "k", testPolicy, 1); !errors.Is(err, errStore) {
		t.Fatalf("err = %v, want local error returned", err)
	}
}
