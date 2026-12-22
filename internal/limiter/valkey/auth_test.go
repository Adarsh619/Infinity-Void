package valkey

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"math/big"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
)

func TestAuthFromEnv(t *testing.T) {
	const pw = "s3cretValkeyPassword"
	for name, tc := range map[string]struct {
		user, password, tls string
		want                Auth
		err                 string // the variable it names; "" = no error
	}{
		"nothing":           {want: Auth{}},
		"password":          {password: pw, want: Auth{Password: pw}},
		"user":              {user: "iv", password: pw, tls: "false", want: Auth{Username: "iv", Password: pw}},
		"tls":               {tls: "true", want: Auth{TLS: true}},
		"all":               {user: "iv", password: pw, tls: "true", want: Auth{Username: "iv", Password: pw, TLS: true}},
		"no password":       {user: "iv", err: "IV_VALKEY_PASSWORD"},
		"tls=yes":           {tls: "yes", err: "IV_VALKEY_TLS"},
		"password with EOL": {password: pw + "\n", err: "IV_VALKEY_PASSWORD"},
		"user with EOL":     {user: "iv\r", password: pw, err: "IV_VALKEY_USERNAME"},
	} {
		t.Setenv("IV_VALKEY_USERNAME", tc.user)
		t.Setenv("IV_VALKEY_PASSWORD", tc.password)
		t.Setenv("IV_VALKEY_TLS", tc.tls)
		got, err := AuthFromEnv()
		if tc.err == "" && (err != nil || got != tc.want) {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
		if tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err) || strings.Contains(err.Error(), pw)) {
			t.Errorf("%s: err = %v, want one that names %s and hides the value", name, err, tc.err)
		}
	}
}

func allow(t *testing.T, addr string, auth Auth, timeout time.Duration, onDialError func(error)) *Store {
	t.Helper()
	c := NewClient(addr, auth, onDialError)
	t.Cleanup(func() { _ = c.Close() })
	return New(c, timeout)
}

func TestPassword(t *testing.T) {
	const right, wrong = "right-password", "wrong-password"
	mr := miniredis.RunT(t)
	mr.RequireAuth(right)
	mr.RequireUserAuth("iv", right+"-of-iv")
	for name, tc := range map[string]struct {
		auth Auth
		ok   bool
	}{
		"password":       {Auth{Password: right}, true},
		"user":           {Auth{Username: "iv", Password: right + "-of-iv"}, true},
		"wrong password": {Auth{Password: wrong}, false},
		"wrong user":     {Auth{Username: "other", Password: wrong}, false},
		"none":           {Auth{}, false},
	} {
		_, err := allow(t, mr.Addr(), tc.auth, 2*time.Second, nil).Allow(t.Context(), "k", slow, 1)
		if (err == nil) != tc.ok {
			t.Errorf("%s: err = %v", name, err)
		}
		if err != nil && (strings.Contains(err.Error(), wrong) || !strings.Contains(strings.ToUpper(err.Error()), "AUTH") && !strings.Contains(err.Error(), "WRONGPASS")) {
			t.Errorf("%s: err = %v, want the reason without the password", name, err)
		}
	}
}

// newTLS starts a miniredis behind TLS and returns a pool that trusts it.
func newTLS(t *testing.T, host string) (*miniredis.Miniredis, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour), DNSNames: []string{host}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	mr := miniredis.NewMiniRedis()
	if err := mr.StartTLS(&tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}, MinVersion: tls.VersionTLS12}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mr.Close)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return mr, pool
}

func localhost(t *testing.T, addr string) string {
	t.Helper()
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	return net.JoinHostPort("localhost", port)
}

func TestTLS(t *testing.T) {
	mr, trusted := newTLS(t, "localhost")
	mr.RequireAuth("pw")
	addr := localhost(t, mr.Addr())
	if _, err := allow(t, addr, Auth{Password: "pw", TLS: true, roots: trusted}, 5*time.Second, nil).Allow(t.Context(), "k", slow, 1); err != nil {
		t.Errorf("trusted authority: %v", err)
	}
	other, otherRoots := newTLS(t, "valkey.example.com")
	for name, tc := range map[string]struct {
		addr  string
		roots *x509.CertPool
	}{"unknown authority": {addr, x509.NewCertPool()}, "wrong host": {localhost(t, other.Addr()), otherRoots}} {
		reasons := make(chan error, 100)
		s := allow(t, tc.addr, Auth{TLS: true, roots: tc.roots}, 5*time.Millisecond, func(err error) {
			select {
			case reasons <- err:
			default:
			}
		})
		if _, err := s.Allow(t.Context(), "k", slow, 1); err == nil {
			t.Errorf("%s: accepted", name)
		}
		select {
		case err := <-reasons:
			if !strings.Contains(err.Error(), "certificate") {
				t.Errorf("%s: reported %v", name, err)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("%s: the reason was never reported", name)
		}
	}
}

// farAway forwards to addr with a delay on every message, and a longer one
// before the first: a TLS handshake with a server in another zone.
func farAway(t *testing.T, addr string, first, oneWay time.Duration) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			b, err := net.Dial("tcp", addr)
			if err != nil {
				_ = c.Close()
				return
			}
			pipe := func(dst, src net.Conn, wait time.Duration) {
				defer func() { _ = dst.Close() }()
				buf := make([]byte, 32<<10)
				for {
					n, err := src.Read(buf)
					if err != nil {
						return
					}
					time.Sleep(wait + oneWay)
					wait = 0
					if _, err := dst.Write(buf[:n]); err != nil {
						return
					}
				}
			}
			go pipe(b, c, first)
			go pipe(c, b, 0)
		}
	}()
	return ln.Addr().String()
}

// One answer fits into the store timeout, but connecting doesn't: TLS, login
// and the first script need several round trips. The connection must still be
// made, or a policy that fails open would never limit anything.
func TestSlowHandshake(t *testing.T) {
	mr, trusted := newTLS(t, "localhost")
	mr.RequireAuth("pw")
	addr := localhost(t, farAway(t, mr.Addr(), 200*time.Millisecond, 15*time.Millisecond))
	s := allow(t, addr, Auth{Password: "pw", TLS: true, roots: trusted}, 60*time.Millisecond, nil)
	if _, err := s.Allow(t.Context(), "k", slow, 1); err == nil {
		t.Fatal("the first call was answered: the test's server isn't slow")
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := s.Allow(t.Context(), "k", slow, 1); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("never connected: %v", err)
		}
	}
	// Also when many requests come at once and need more connections.
	many := func() (failed int) {
		var wg sync.WaitGroup
		var mu sync.Mutex
		for range 8 {
			wg.Go(func() {
				if _, err := s.Allow(t.Context(), "k", slow, 1); err != nil {
					mu.Lock()
					failed++
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		return failed
	}
	for deadline := time.Now().Add(5 * time.Second); many() > 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("parallel calls keep failing")
		}
	}
}

// With a wrong password on a distant server, the timeout ends before the
// refusal arrives. The reason must still come out.
func TestLateErrorIsReported(t *testing.T) {
	mr := miniredis.RunT(t)
	mr.RequireAuth("pw")
	s := allow(t, farAway(t, mr.Addr(), 0, 30*time.Millisecond), Auth{Password: "wrong"}, 20*time.Millisecond, nil)
	var err error
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if _, err = s.Allow(t.Context(), "k", slow, 1); err != nil && strings.Contains(err.Error(), "WRONGPASS") {
			return
		}
	}
	t.Errorf("err = %v, want it to mention WRONGPASS", err)
}

// A server that hangs must not pile up work without limit, and everything it
// held up must be free again afterwards.
func TestHungServerIsBounded(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0") // accepts in the kernel, never answers
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	s := allow(t, ln.Addr().String(), Auth{}, 50*time.Millisecond, nil)
	// More than a few times the pool, and calls whose callers have left would
	// keep the connections busy while live ones wait behind them.
	if pool := s.client.Options().PoolSize; pool < 100 || cap(s.slots) != 3*pool {
		t.Fatalf("pool %d, %d calls at most; want at least 100, and 3 times the pool", pool, cap(s.slots))
	}
	before := runtime.NumGoroutine()
	var wg sync.WaitGroup
	for range 2 * cap(s.slots) {
		wg.Go(func() { _, _ = s.Allow(context.Background(), "k", slow, 1) })
	}
	wg.Wait()
	if n := runtime.NumGoroutine() - before; n > 2*cap(s.slots) {
		t.Errorf("%d goroutines left behind by %d calls", n, cap(s.slots))
	}
	if _, err := s.Allow(context.Background(), "k", slow, 1); err == nil || !strings.Contains(err.Error(), "too many calls") {
		t.Errorf("with everything in use: %v, want a refusal", err)
	}
	for deadline := time.Now().Add(4 * time.Second); len(s.slots) > 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d calls never ended", len(s.slots))
		}
	}
}

// An answer that gets lost must not make the client run the script again: one
// request would be counted several times.
func TestLostAnswerCountsOnce(t *testing.T) {
	mr := miniredis.RunT(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	var scripts atomic.Int64
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			b, err := net.Dial("tcp", mr.Addr())
			if err != nil {
				return
			}
			var lose atomic.Bool
			go func() {
				buf := make([]byte, 32<<10)
				for {
					n, err := c.Read(buf)
					if err != nil {
						_ = b.Close()
						return
					}
					if strings.Contains(strings.ToLower(string(buf[:n])), "evalsha") {
						scripts.Add(1)
						lose.Store(true)
					}
					_, _ = b.Write(buf[:n])
				}
			}()
			go func() {
				defer func() { _ = c.Close() }()
				buf := make([]byte, 32<<10)
				for {
					n, err := b.Read(buf)
					if err != nil || lose.Load() {
						return
					}
					_, _ = c.Write(buf[:n])
				}
			}()
		}
	}()
	if _, err := allow(t, ln.Addr().String(), Auth{}, 3*time.Second, nil).Allow(t.Context(), "k", slow, 1); err == nil {
		t.Fatal("the lost answer arrived")
	}
	if n := scripts.Load(); n != 1 {
		t.Errorf("the script was sent %d times, want 1", n)
	}
}

func TestExplain(t *testing.T) {
	mr := miniredis.RunT(t)
	s := allow(t, mr.Addr(), Auth{}, time.Second, nil)
	timeout := errors.New("no answer")
	at := func(age time.Duration) { s.late.Store(&lateError{errors.New("WRONGPASS"), time.Now().Add(-age)}) }
	at(time.Second)
	if err := s.explain(timeout); !strings.Contains(err.Error(), "WRONGPASS") || !errors.Is(err, timeout) {
		t.Errorf("recent: %v", err)
	}
	at(2 * time.Minute)
	if err := s.explain(timeout); strings.Contains(err.Error(), "WRONGPASS") {
		t.Errorf("old: %v, want it left out", err)
	}
	at(0)
	if _, err := s.Allow(t.Context(), "k", slow, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.explain(timeout); strings.Contains(err.Error(), "WRONGPASS") {
		t.Errorf("after a call that worked: %v", err)
	}
}
