//go:build integration

package valkey

import (
	"context"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// Run with: VALKEY_ADDR=localhost:6380 go test -tags=integration ./internal/limiter/valkey/
func TestValkeyRealBurst(t *testing.T) {
	addr := os.Getenv("VALKEY_ADDR")
	if addr == "" {
		t.Skip("VALKEY_ADDR not set")
	}
	c := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { _ = c.Close() })
	if err := c.Ping(context.Background()).Err(); err != nil {
		t.Fatalf("ping %s: %v", addr, err)
	}
	// Unique key so reruns within the TTL don't see old state.
	key := "it-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	burstThenDeny(t, New(c, time.Second), key)
}
