package limiter

import (
	"math"
	"strings"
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
		"name with colon":       {Name: "a:b", Rate: 1, Period: time.Second, Burst: 1},
		"name with brace":       {Name: "a}b", Rate: 1, Period: time.Second, Burst: 1},
		"name with NUL":         {Name: "a\x00b", Rate: 1, Period: time.Second, Burst: 1},
		"name with space":       {Name: "a b", Rate: 1, Period: time.Second, Burst: 1},
		"name too long":         {Name: strings.Repeat("x", 65), Rate: 1, Period: time.Second, Burst: 1},
		"ns overflow":           {Name: "p", Rate: 1, Period: 8760 * time.Hour, Burst: 400},
		"beyond 2^53 us":        {Name: "p", Rate: 1, Period: 24 * time.Hour, Burst: 200000},
		"truncation over 1%":    {Name: "p", Rate: 500001, Period: time.Second, Burst: 1},
	}
	for name, p := range bad {
		if err := p.Validate(); err == nil {
			t.Errorf("%s: Validate() = nil, want error", name)
		}
	}
	for _, good := range []Policy{
		{Name: "echo-per-ip", Rate: 10, Period: time.Second, Burst: 10},
		{Name: "partner.v2", Rate: 100, Period: time.Minute, Burst: 20},
		{Name: "p", Rate: 3, Period: time.Second, Burst: 1}, // T truncation 1µs of 333333µs
		{Name: "bench", Rate: 1_000_000, Period: time.Second, Burst: 1_000_000},
		// Real loss = remainder / whole period: 0.005%, 0.01% and 0.6%, all under 1%.
		{Name: "p", Rate: 7000, Period: time.Minute, Burst: 1},
		{Name: "p", Rate: 9999, Period: time.Minute, Burst: 1},
		{Name: "p", Rate: 7000, Period: time.Second, Burst: 1},
	} {
		if err := good.Validate(); err != nil {
			t.Errorf("%+v: Validate() = %v, want nil", good, err)
		}
	}
}

func TestGCRARefillBoundary(t *testing.T) {
	var tat int64
	for range 10 {
		_, tat = GCRA(tat, start, testPolicy, 1)
	}
	if d, _ := GCRA(tat, start+99_999, testPolicy, 1); d.Allowed {
		t.Fatal("allowed 1µs before the refill")
	}
	if d, _ := GCRA(tat, start+100_000, testPolicy, 1); !d.Allowed {
		t.Fatal("denied exactly at the refill")
	}
}

func TestGCRADeniedResetAfter(t *testing.T) {
	var tat int64
	for range 10 {
		_, tat = GCRA(tat, start, testPolicy, 1)
	}
	if d, _ := GCRA(tat, start, testPolicy, 1); d.Allowed || d.ResetAfter != time.Second {
		t.Fatalf("11th: Allowed=%v ResetAfter=%v, want denied with 1s", d.Allowed, d.ResetAfter)
	}
}

func TestGCRARemainingWithCost(t *testing.T) {
	if d, _ := GCRA(0, start, testPolicy, 3); !d.Allowed || d.Remaining != 7 {
		t.Fatalf("cost 3: Allowed=%v Remaining=%d, want true 7", d.Allowed, d.Remaining)
	}
}

func TestSettleTAT(t *testing.T) {
	p := Policy{Name: "p", Rate: 1000, Period: time.Second, Burst: 10} // T = 1ms
	const T = 1000
	for name, tc := range map[string]struct{ tat, delta, want int64 }{
		"charge a new key":             {0, 3, start + 3*T},
		"charge a used key":            {start + 2*T, 3, start + 5*T},
		"charge beyond the burst":      {start + 10*T, 20, start + 30*T},
		"refund":                       {start + 10*T, -7, start + 3*T},
		"refund more than is owed":     {start + 2*T, -7, start},
		"refund a full bucket":         {start - 5*T, -7, start},
		"nothing":                      {start + 2*T, 0, start + 2*T},
		"huge charge":                  {start + 2*T, math.MaxInt64, start + maxSpanMicros},
		"huge charge on a huge debt":   {start + maxSpanMicros, math.MaxInt64, start + maxSpanMicros},
		"huge refund":                  {start + 2*T, math.MinInt64, start},
		"huge refund on a huge charge": {start + maxSpanMicros, math.MinInt64, start},
	} {
		if got := SettleTAT(tc.tat, start, p, tc.delta); got != tc.want {
			t.Errorf("%s: %d, want %d", name, got-start, tc.want-start)
		}
	}
	// The largest debt must still give a sane decision.
	d, _ := GCRA(start+maxSpanMicros, start, p, 1)
	if d.Allowed || d.RetryAfter <= 0 || d.ResetAfter <= 0 {
		t.Errorf("with the largest debt: %+v", d)
	}
}
