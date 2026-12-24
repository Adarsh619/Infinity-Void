//go:build integration

package valkey

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Run with: VALKEY_ADDR=localhost:6380 go test -tags=integration ./internal/limiter/valkey/
func TestValkeyRealBurst(t *testing.T) {
	addr := os.Getenv("VALKEY_ADDR")
	if addr == "" {
		t.Skip("VALKEY_ADDR not set")
	}
	c := NewClient(addr, Auth{}, nil)
	t.Cleanup(func() { _ = c.Close() })
	if err := c.Ping(context.Background()).Err(); err != nil {
		t.Fatalf("ping %s: %v", addr, err)
	}
	// Unique key so reruns within the TTL don't see old state.
	key := "it-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	burstThenDeny(t, New(c, time.Second), key)
}

// The permissions named in docs/06-security-compliance.md must be enough.
func TestValkeyLeastPrivilege(t *testing.T) {
	addr := os.Getenv("VALKEY_ADDR")
	if addr == "" {
		t.Skip("VALKEY_ADDR not set")
	}
	ctx, root := context.Background(), NewClient(addr, Auth{}, nil)
	t.Cleanup(func() { _ = root.Close() })
	user := "it-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	rules := strings.Fields("on >pw ~iv:* -@all +eval +evalsha +get +set +time")
	args := []any{"ACL", "SETUSER", user}
	for _, r := range rules {
		args = append(args, r)
	}
	if err := root.Do(ctx, args...).Err(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Do(ctx, "ACL", "DELUSER", user).Err() })
	_ = root.ScriptFlush(ctx).Err() // so that EVAL is needed too

	c := NewClient(addr, Auth{Username: user, Password: "pw"}, nil)
	t.Cleanup(func() { _ = c.Close() })
	burstThenDeny(t, New(c, time.Second), user)
	settleAndCheck(t, New(c, time.Second), user+"-settle")
	if err := c.Get(ctx, "other").Err(); err == nil || !strings.Contains(err.Error(), "NOPERM") {
		t.Errorf("reading another key: %v, want NOPERM", err)
	}
	wrong := NewClient(addr, Auth{Username: user, Password: "wrong"}, nil)
	t.Cleanup(func() { _ = wrong.Close() })
	if _, err := New(wrong, time.Second).Allow(ctx, user, slow, 1); err == nil || !strings.Contains(err.Error(), "WRONGPASS") {
		t.Errorf("wrong password: %v", err)
	}
}
