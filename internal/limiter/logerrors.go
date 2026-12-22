package limiter

import (
	"log/slog"
	"sync"
	"time"
)

// LogErrors returns a hook that logs the first error it gets at once under
// msg, then at most one line per interval with the number of errors since the
// last one. With fail-open, an unreachable store otherwise removes every
// global limit without a word in the log.
func LogErrors(log *slog.Logger, msg string, interval time.Duration) func(error) {
	var (
		mu    sync.Mutex
		last  time.Time
		count int
	)
	return func(err error) {
		mu.Lock()
		count++
		if !last.IsZero() && time.Since(last) < interval {
			mu.Unlock()
			return
		}
		n := count
		last, count = time.Now(), 0
		mu.Unlock() // before logging: a slow log must not hold up every request
		log.Warn(msg, "err", err, "errors", n)
	}
}
