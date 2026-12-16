package limiter

import "time"

// GCRA applies the Generic Cell Rate Algorithm (see docs/03-algorithms.md).
//
// tat is the stored theoretical arrival time and now the current time, both
// in microseconds; a tat of 0 means the key is new. It returns the decision
// and the TAT to store, which is unchanged when the request is denied.
// p must be valid (see Policy.Validate).
func GCRA(tat, now int64, p Policy, cost int64) (Decision, int64) {
	if cost <= 0 {
		cost = 1
	}
	if cost > p.Burst {
		// Can never pass; capping keeps T*cost from overflowing int64.
		cost = p.Burst + 1
	}
	t := p.emissionInterval()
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

func micros(us int64) time.Duration { return time.Duration(us) * time.Microsecond }
