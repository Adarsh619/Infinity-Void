package limiter

import "time"

// GCRA applies the Generic Cell Rate Algorithm (see docs/03-algorithms.md).
//
// tat is the stored theoretical arrival time and now the current time, both
// in microseconds; a tat of 0 means the key is new. It returns the decision
// and the TAT to store, which is unchanged when the request is denied.
// p must be valid (see Policy.Validate).
func GCRA(tat, now int64, p Policy, cost int64) (Decision, int64) {
	cost = NormalizeCost(p, cost)
	t := p.EmissionInterval()
	tau := t * p.Burst
	stored := tat
	if tat < now {
		tat = now
	}
	newTAT := tat + t*cost
	allowAt := newTAT - tau

	if allowAt > now {
		return Decision{
			Allowed:    false,
			Limit:      p.Burst,
			Remaining:  0,
			RetryAfter: micros(allowAt - now),
			ResetAfter: micros(tat - now),
		}, stored
	}
	return Decision{
		Allowed:    true,
		Limit:      p.Burst,
		Remaining:  (now - allowAt) / t,
		ResetAfter: micros(newTAT - now),
	}, newTAT
}

// SettleTAT is the math behind Settle: the TAT to store after charging delta
// more, or refunding -delta. A charge may go beyond the burst; the key is then
// in debt. A refund never makes a bucket fuller than full, so the result is
// never before now. p must be valid (see Policy.Validate).
func SettleTAT(tat, now int64, p Policy, delta int64) int64 {
	shift, maxDebt := SettleShift(p, delta)
	return max(now, min(max(tat, now)+shift, now+maxDebt))
}

// SettleShift returns how far delta moves the TAT, and the largest debt, both
// in microseconds. delta is capped so that T*delta cannot overflow int64; the
// cap is still enough to reach the largest debt, or to refund it. Every store
// must apply both.
func SettleShift(p Policy, delta int64) (shift, maxDebt int64) {
	t := p.EmissionInterval()
	most := maxSpanMicros/t + 1
	return t * min(max(delta, -most), most), maxSpanMicros
}

func micros(us int64) time.Duration { return time.Duration(us) * time.Microsecond }

// NormalizeCost maps cost into [1, Burst+1]: values <= 0 count as 1, and
// anything above Burst (which can never pass) is capped so T*cost cannot
// overflow int64. Every store must apply it before running GCRA.
func NormalizeCost(p Policy, cost int64) int64 {
	if cost <= 0 {
		return 1
	}
	if cost > p.Burst {
		return p.Burst + 1
	}
	return cost
}
