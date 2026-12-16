package limiter

import (
	"testing"
	"time"
)

// 10 requests per second, burst 10: T = 100_000µs, tau = 1_000_000µs.
var testPolicy = Policy{Name: "t", Rate: 10, Period: time.Second, Burst: 10}

const start int64 = 1_000_000_000 // an arbitrary "now" in µs

func TestGCRABurstThenDeny(t *testing.T) {
	var tat int64 // zero value: the key has never been seen
	for i := range 10 {
		d, next := GCRA(tat, start, testPolicy, 1)
		if !d.Allowed {
			t.Fatalf("request %d denied, want allowed", i+1)
		}
		if want := int64(9 - i); d.Remaining != want {
			t.Fatalf("request %d: Remaining = %d, want %d", i+1, d.Remaining, want)
		}
		if d.Limit != 10 {
			t.Fatalf("Limit = %d, want 10", d.Limit)
		}
		tat = next
	}

	d, next := GCRA(tat, start, testPolicy, 1)
	if d.Allowed {
		t.Fatal("11th request allowed, want denied")
	}
	if d.RetryAfter != 100*time.Millisecond {
		t.Fatalf("RetryAfter = %v, want 100ms", d.RetryAfter)
	}
	if d.Remaining != 0 {
		t.Fatalf("Remaining = %d, want 0", d.Remaining)
	}
	if next != tat {
		t.Fatalf("denied request changed TAT: %d -> %d", tat, next)
	}
}

func TestGCRARefill(t *testing.T) {
	var tat int64
	for range 10 {
		_, tat = GCRA(tat, start, testPolicy, 1)
	}
	if d, _ := GCRA(tat, start, testPolicy, 1); d.Allowed {
		t.Fatal("11th request allowed at start, want denied")
	}
	if d, _ := GCRA(tat, start+100_000, testPolicy, 1); !d.Allowed {
		t.Fatal("request after 100ms denied, want allowed (one token refilled)")
	}
}

func TestGCRACostAboveBurst(t *testing.T) {
	d, next := GCRA(0, start, testPolicy, 11)
	if d.Allowed {
		t.Fatal("cost 11 with burst 10 allowed, want denied")
	}
	if d.RetryAfter != 100*time.Millisecond { // 11*T - tau
		t.Fatalf("RetryAfter = %v, want 100ms", d.RetryAfter)
	}
	if next != 0 {
		t.Fatalf("denied request stored TAT %d, want unchanged 0", next)
	}
}

// A huge weight must not overflow int64 and wrap into an "allowed" request.
func TestGCRAHugeCostDenied(t *testing.T) {
	p := Policy{Name: "slow", Rate: 1, Period: time.Second, Burst: 10}
	d, next := GCRA(0, start, p, 9_300_000_000_000)
	if d.Allowed {
		t.Fatal("cost 9.3e12 allowed, want denied")
	}
	if d.RetryAfter <= 0 || d.Remaining != 0 || next != 0 {
		t.Fatalf("got RetryAfter=%v Remaining=%d TAT=%d; want >0, 0, 0", d.RetryAfter, d.Remaining, next)
	}
}

func TestGCRAResetAfter(t *testing.T) {
	d, _ := GCRA(0, start, testPolicy, 1)
	if d.ResetAfter != 100*time.Millisecond {
		t.Fatalf("ResetAfter = %v, want 100ms", d.ResetAfter)
	}
}

func TestGCRANonPositiveCostCountsAsOne(t *testing.T) {
	for _, cost := range []int64{0, -5} {
		d, _ := GCRA(0, start, testPolicy, cost)
		if !d.Allowed || d.Remaining != 9 {
			t.Fatalf("cost %d: Allowed=%v Remaining=%d, want true 9", cost, d.Allowed, d.Remaining)
		}
	}
}

func TestPolicyValidate(t *testing.T) {
	if err := testPolicy.Validate(); err != nil {
		t.Fatalf("valid policy: %v", err)
	}
	bad := map[string]Policy{
		"zero rate":             {Name: "p", Rate: 0, Period: time.Second, Burst: 1},
		"zero period":           {Name: "p", Rate: 1, Period: 0, Burst: 1},
		"zero burst":            {Name: "p", Rate: 1, Period: time.Second, Burst: 0},
		"empty name":            {Name: "", Rate: 1, Period: time.Second, Burst: 1},
		"sub-µs rate":           {Name: "p", Rate: 2_000_000, Period: time.Second, Burst: 1},
		"burst overflows int64": {Name: "p", Rate: 1, Period: time.Second, Burst: 10_000_000_000_000},
	}
	for name, p := range bad {
		if err := p.Validate(); err == nil {
			t.Errorf("%s: Validate() = nil, want error", name)
		}
	}
}
