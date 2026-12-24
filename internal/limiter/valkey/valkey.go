// Package valkey is the global stage of the limiter: GCRA state shared by all
// gateway nodes, updated atomically by one Lua script per decision.
package valkey

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	_ "embed"
	"errors"
	"fmt"
	"net"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/logging"
	"github.com/redis/go-redis/v9/maintnotifications"

	"github.com/Adarsh619/infinity-void/internal/limiter"
)

var (
	//go:embed gcra.lua
	gcraLua string
	//go:embed settle.lua
	settleLua string

	gcraScript   = redis.NewScript(gcraLua)
	settleScript = redis.NewScript(settleLua)
)

// Store implements limiter.Store on Valkey (or any Redis-compatible server).
type Store struct {
	client  *redis.Client
	timeout time.Duration
	slots   chan struct{}             // one per call in progress
	late    atomic.Pointer[lateError] // of the latest finished call; nil = it worked
}

// Auth is how to log in to Valkey. The zero value is a plain connection
// without a password.
type Auth struct {
	Username, Password string
	TLS                bool

	roots *x509.CertPool // nil = the system's; for tests
}

// AuthFromEnv reads IV_VALKEY_USERNAME, IV_VALKEY_PASSWORD and IV_VALKEY_TLS.
// Its errors name the variable but never include a value.
func AuthFromEnv() (Auth, error) {
	a := Auth{Username: os.Getenv("IV_VALKEY_USERNAME"), Password: os.Getenv("IV_VALKEY_PASSWORD")}
	// Rejected, not trimmed, like IV_KEY_PEPPER: usually a line break from a file.
	for name, v := range map[string]string{"IV_VALKEY_USERNAME": a.Username, "IV_VALKEY_PASSWORD": a.Password} {
		if v != strings.TrimSpace(v) {
			return Auth{}, errors.New(name + " has leading or trailing whitespace")
		}
	}
	if a.Username != "" && a.Password == "" {
		return Auth{}, errors.New("IV_VALKEY_USERNAME needs IV_VALKEY_PASSWORD")
	}
	switch os.Getenv("IV_VALKEY_TLS") {
	case "", "false":
	case "true":
		a.TLS = true
	default:
		return Auth{}, errors.New("IV_VALKEY_TLS must be true or false")
	}
	return a, nil
}

// lateError is the result of a call that nobody waited for any more.
type lateError struct {
	err error
	at  time.Time
}

// NewClient returns a client for addr. ContextTimeoutEnabled makes socket
// reads/writes honour the per-call context deadline, which bounds what a server
// that accepts but never answers can hold up.
//
// onDialError, if set, gets every failed connection attempt. The Store's own
// error can't say why: its few milliseconds end before the dial does.
func NewClient(addr string, auth Auth, onDialError func(error)) *redis.Client {
	opt := &redis.Options{
		Addr: addr, Username: auth.Username, Password: auth.Password,
		ContextTimeoutEnabled: true, DialTimeout: 5 * time.Second,
		// go-redis's default of 10 per CPU is little for a small container: with
		// 10 connections, a burst would have to queue.
		PoolSize: max(100, 10*runtime.GOMAXPROCS(0)),
		// A script whose answer got lost must not run, and count, again.
		MaxRetries: -1,
		// Neither is of use here, and each costs a round trip and a permission.
		DisableIdentity:          true,
		MaintNotificationsConfig: &maintnotifications.Config{Mode: maintnotifications.ModeDisabled},
	}
	if auth.TLS {
		opt.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: auth.roots} // the dialer adds the host name
	}
	dial := redis.NewDialer(opt)
	opt.Dialer = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dial(ctx, network, addr)
		if err != nil && onDialError != nil && !errors.Is(ctx.Err(), context.Canceled) { // cancelled = shutting down
			onDialError(err)
		}
		return c, err
	}
	return redis.NewClient(opt)
}

// go-redis prints plain text to stderr for every failed dial. onDialError and
// the errors it returns cover that, so keep its output out of the JSON log.
func init() { logging.Disable() }

const (
	// finishTimeout bounds a call after its caller has stopped waiting.
	finishTimeout = 2 * time.Second
	// lateErrorAge is how long a late error may explain a timeout.
	lateErrorAge = time.Minute
)

// New returns a Store. Every call waits at most timeout for the answer.
// The client must have ContextTimeoutEnabled set (use NewClient).
func New(c *redis.Client, timeout time.Duration) *Store {
	return &Store{
		client: c, timeout: timeout,
		// A small multiple of the connections. With a long queue, an overloaded
		// server would spend its time on calls whose callers have left.
		slots: make(chan struct{}, 3*c.Options().PoolSize),
	}
}

// run executes the script and waits at most s.timeout for its answer. The call
// itself goes on after that: a new connection needs several round trips for
// TLS, login and the script. Cut off at a few milliseconds, a connection to a
// distant server would never be finished, and each timeout would cost one.
func (s *Store) run(ctx context.Context, script *redis.Script, key string, args ...any) ([]int64, error) {
	select {
	case s.slots <- struct{}{}:
	default:
		return nil, s.explain(errors.New("too many calls are waiting for an answer"))
	}
	type answer struct {
		res []int64
		err error
	}
	done := make(chan answer, 1)
	go func() {
		defer func() { <-s.slots }()
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finishTimeout)
		defer cancel()
		res, err := script.Run(ctx, s.client, []string{key}, args...).Int64Slice()
		if err != nil {
			s.late.Store(&lateError{err, time.Now()})
		} else if s.late.Load() != nil {
			s.late.Store(nil)
		}
		done <- answer{res, err}
	}()
	wait := time.NewTimer(s.timeout)
	defer wait.Stop()
	select {
	case a := <-done:
		return a.res, a.err
	case <-wait.C:
		return nil, s.explain(fmt.Errorf("no answer within %v", s.timeout))
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// explain adds what went wrong with an earlier call. Its caller had already
// stopped waiting, so nobody has seen that error, a refused login for example.
func (s *Store) explain(err error) error {
	if last := s.late.Load(); last != nil && time.Since(last.at) < lateErrorAge {
		return fmt.Errorf("%w; an earlier call failed: %w", err, last.err)
	}
	return err
}

// Allow implements limiter.Limiter. Store failures and timeouts are returned
// as errors; the caller (limiter.Tiered) applies the policy's fail mode. A call
// that timed out may still be counted.
func (s *Store) Allow(ctx context.Context, key string, p limiter.Policy, cost int64) (limiter.Decision, error) {
	if err := p.Validate(); err != nil {
		return limiter.Decision{}, err
	}
	t := p.EmissionInterval()
	res, err := s.run(ctx, gcraScript, bucketKey(p, key), t, t*p.Burst, limiter.NormalizeCost(p, cost))
	if err != nil {
		return limiter.Decision{}, fmt.Errorf("valkey gcra: %w", err)
	}
	if len(res) != 4 {
		return limiter.Decision{}, fmt.Errorf("valkey gcra: unexpected reply %v", res)
	}
	return limiter.Decision{
		Allowed:    res[0] == 1,
		Limit:      p.Burst,
		Remaining:  res[1],
		RetryAfter: time.Duration(res[2]) * time.Microsecond,
		ResetAfter: time.Duration(res[3]) * time.Microsecond,
	}, nil
}

// Settle implements limiter.Store. Like Allow, a call that timed out may still
// be counted.
func (s *Store) Settle(ctx context.Context, key string, p limiter.Policy, delta int64) error {
	if err := p.Validate(); err != nil {
		return err
	}
	if delta == 0 {
		return nil
	}
	shift, maxDebt := limiter.SettleShift(p, delta)
	if _, err := s.run(ctx, settleScript, bucketKey(p, key), shift, maxDebt); err != nil {
		return fmt.Errorf("valkey settle: %w", err)
	}
	return nil
}

// bucketKey names a bucket. The {…} hash tag pins it to one cluster slot.
func bucketKey(p limiter.Policy, key string) string {
	return fmt.Sprintf("iv:{%s:%s}", p.Name, key)
}
