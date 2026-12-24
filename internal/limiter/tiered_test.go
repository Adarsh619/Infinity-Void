package limiter

import (
	"context"
	"errors"
	"math"
	"slices"
	"testing"
	"time"
)

// fakeLimiter returns a fixed decision/error and counts calls.
type fakeLimiter struct {
	d     Decision
	err   error
	calls int

	settled   []int64
	settleErr error
}

func (f *fakeLimiter) Allow(context.Context, string, Policy, int64) (Decision, error) {
	f.calls++
	return f.d, f.err
}

func (f *fakeLimiter) Settle(_ context.Context, _ string, _ Policy, delta int64) error {
	f.settled = append(f.settled, delta)
	return f.settleErr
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

// A request that the global stage refuses costs 1 on this node, whatever it
// asked for: enough to slow a flood, too little for a few retries to lock it.
func TestTieredDeniedReservation(t *testing.T) {
	denied, down := &fakeLimiter{d: Decision{Allowed: false}}, &fakeLimiter{err: errStore}
	open := testPolicy
	open.FailOpen = true
	for name, tc := range map[string]struct {
		global *fakeLimiter
		p      Policy
		cost   int64
		want   []int64
	}{
		"denied, cost 5":             {denied, testPolicy, 5, []int64{-4}},
		"denied, cost 2":             {denied, testPolicy, 2, []int64{-1}},
		"denied, cost 1":             {denied, testPolicy, 1, nil},
		"denied, cost 0 = 1":         {denied, testPolicy, 0, nil},
		"store down, fail closed":    {down, testPolicy, 5, []int64{-4}},
		"store down, fail open":      {down, open, 5, nil},
		"allowed":                    {&fakeLimiter{d: Decision{Allowed: true}}, testPolicy, 5, nil},
		"store down, closed, cost 1": {down, testPolicy, 1, nil},
	} {
		local := &fakeLimiter{d: Decision{Allowed: true}}
		if _, err := (&Tiered{Local: local, Global: tc.global}).Allow(t.Context(), "k", tc.p, tc.cost); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !slices.Equal(local.settled, tc.want) {
			t.Errorf("%s: local corrected by %v, want %v", name, local.settled, tc.want)
		}
		if len(tc.global.settled) != 0 {
			t.Errorf("%s: global corrected by %v, want nothing", name, tc.global.settled)
		}
	}
}

func TestTieredSettle(t *testing.T) {
	known, unknown := Decision{Allowed: true, Remaining: 3}, Decision{Allowed: true, Remaining: -1}
	for name, tc := range map[string]struct {
		d                Decision
		reserved, actual int64
		local, global    int64
	}{
		"more than reserved":    {known, 5, 12, 7, 7},
		"took the last":         {Decision{Allowed: true}, 5, 12, 7, 7}, // Remaining 0 is known
		"less than reserved":    {known, 5, 2, -3, -3},
		"everything back":       {known, 5, 0, -5, -5},
		"reserved 0 counts 1":   {known, 0, 4, 3, 3}, // as in Allow
		"negative actual":       {known, 5, -9, -5, -5},
		"largest actual":        {known, 5, math.MaxInt64, math.MaxInt64 - 5, math.MaxInt64 - 5},
		"reservation uncounted": {unknown, 5, 12, 7, 12},
		"uncounted, free":       {unknown, 5, 0, -5, 0},
	} {
		local, global := &fakeLimiter{}, &fakeLimiter{}
		if err := (&Tiered{Local: local, Global: global}).Settle(t.Context(), "k", testPolicy, tc.reserved, tc.actual, tc.d); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !slices.Equal(local.settled, []int64{tc.local}) || !slices.Equal(global.settled, []int64{tc.global}) {
			t.Errorf("%s: local %v, global %v; want %d, %d", name, local.settled, global.settled, tc.local, tc.global)
		}
	}
}

func TestTieredSettleStoreError(t *testing.T) {
	var reported error
	local, global := &fakeLimiter{}, &fakeLimiter{settleErr: errStore}
	tr := &Tiered{Local: local, Global: global, OnStoreError: func(err error) { reported = err }}
	err := tr.Settle(t.Context(), "k", testPolicy, 5, 12, Decision{Allowed: true})
	if !errors.Is(err, errStore) || !errors.Is(reported, errStore) {
		t.Errorf("returned %v, reported %v; want %v twice", err, reported, errStore)
	}
	if !slices.Equal(local.settled, []int64{7}) {
		t.Errorf("local corrected by %v, want 7", local.settled)
	}
	tr.OnStoreError = nil // must not panic
	_ = tr.Settle(t.Context(), "k", testPolicy, 5, 12, Decision{Allowed: true})
}
