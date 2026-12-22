package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	commonv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/common/ratelimit/v3"
	rlsv3 "github.com/envoyproxy/go-control-plane/envoy/service/ratelimit/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	"github.com/Adarsh619/infinity-void/internal/keyhash"
	"github.com/Adarsh619/infinity-void/internal/testport"
)

func dial(t *testing.T, addr string) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.WaitForReady(true)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// The whole process against an in-memory Valkey: serve, limit, report, stop.
func TestRun(t *testing.T) {
	grpcAddr, metricsAddr := testport.Addr(t), testport.Addr(t)
	cfg := filepath.Join(t.TempDir(), "ratelimitd.yaml")
	yaml := "grpc_listen: '" + grpcAddr + "'\nmetrics_listen: '" + metricsAddr + "'\nvalkey_addr: '" + miniredis.RunT(t).Addr() + "'\n" +
		"store_timeout: 1s\ndomains: [{domain: d, descriptors: [{key: k, rate_limit: {unit: hour, requests_per_unit: 1}}]}]\n"
	if err := os.WriteFile(cfg, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(keyhash.EnvVar, keyhash.DevPepper)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var logs bytes.Buffer
	stopped := false
	done := make(chan error, 1)
	go func() {
		err := run(ctx, func() { stopped = true }, options{config: cfg}, slog.New(slog.NewJSONHandler(&logs, nil)))
		if ctx.Err() == nil { // or the client below would only report "connection refused"
			t.Errorf("run ended early: %v", err)
		}
		done <- err
	}()

	conn := dial(t, grpcAddr)
	rpc, cancelRPC := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelRPC()
	if h, err := healthpb.NewHealthClient(conn).Check(rpc, &healthpb.HealthCheckRequest{}); err != nil || h.Status != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("health = %v, %v", h, err)
	}
	req := &rlsv3.RateLimitRequest{Domain: "d", Descriptors: []*commonv3.RateLimitDescriptor{
		{Entries: []*commonv3.RateLimitDescriptor_Entry{{Key: "k", Value: "v"}}},
	}}
	for _, want := range []rlsv3.RateLimitResponse_Code{rlsv3.RateLimitResponse_OK, rlsv3.RateLimitResponse_OVER_LIMIT} {
		if resp, err := rlsv3.NewRateLimitServiceClient(conn).ShouldRateLimit(rpc, req); err != nil || resp.OverallCode != want {
			t.Fatalf("got %v, %v, want %v", resp, err, want)
		}
	}
	for path, want := range map[string]string{"/healthz": "ok", "/metrics": "iv_rls_requests_total{"} {
		resp, err := http.Get("http://" + metricsAddr + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), want) {
			t.Errorf("%s: %d, want 200 containing %q", path, resp.StatusCode, want)
		}
	}

	cancel() // what SIGTERM does
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not stop")
	}
	if !stopped {
		t.Error("stop not called: a second signal would not exit at once")
	}
	if !strings.Contains(logs.String(), "DEV-ONLY") {
		t.Error("no dev-pepper warning")
	}
}

func TestRunFailsFast(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = busy.Close() }()
	base := "valkey_addr: '127.0.0.1:1'\ndomains: [{domain: d, descriptors: [{key: k, rate_limit: {unit: hour, requests_per_unit: 1}}]}]\n"
	for name, tc := range map[string]struct{ yaml, pepper string }{
		"no pepper":         {base, ""},
		"bad config":        {"nope: 1\n", keyhash.DevPepper},
		"grpc port busy":    {"grpc_listen: '" + busy.Addr().String() + "'\n" + base, keyhash.DevPepper},
		"metrics port busy": {"grpc_listen: '" + testport.Addr(t) + "'\nmetrics_listen: '" + busy.Addr().String() + "'\n" + base, keyhash.DevPepper},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := filepath.Join(t.TempDir(), "ratelimitd.yaml")
			if err := os.WriteFile(cfg, []byte(tc.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv(keyhash.EnvVar, tc.pepper)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := run(ctx, func() {}, options{config: cfg}, slog.New(slog.DiscardHandler)); err == nil {
				t.Fatal("run = nil, want an error")
			}
		})
	}
}

// start runs the process with extra config lines and waits until it serves.
// stop is what SIGTERM does; done gets run's result.
func start(t *testing.T, valkeyAddr, extra string, logs io.Writer) (conn *grpc.ClientConn, metricsURL, cfg string, stop func(), done <-chan error) {
	t.Helper()
	grpcAddr, metricsAddr := testport.Addr(t), testport.Addr(t)
	cfg = filepath.Join(t.TempDir(), "ratelimitd.yaml")
	yaml := "grpc_listen: '" + grpcAddr + "'\nmetrics_listen: '" + metricsAddr + "'\nvalkey_addr: '" + valkeyAddr + "'\n" + extra +
		"domains: [{domain: d, descriptors: [{key: k, rate_limit: {unit: hour, requests_per_unit: 5}}]}]\n"
	if err := os.WriteFile(cfg, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(keyhash.EnvVar, keyhash.DevPepper)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	c := make(chan error, 1)
	go func() {
		err := run(ctx, func() {}, options{config: cfg}, slog.New(slog.NewJSONHandler(logs, nil)))
		if ctx.Err() == nil {
			t.Errorf("run ended early: %v", err)
		}
		c <- err
	}()
	conn = dial(t, grpcAddr)
	rpc, cancelRPC := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelRPC()
	if _, err := healthpb.NewHealthClient(conn).Check(rpc, &healthpb.HealthCheckRequest{}); err != nil {
		t.Fatal(err)
	}
	return conn, "http://" + metricsAddr + "/metrics", cfg, cancel, c
}

func waitStopped(t *testing.T, done <-chan error, within time.Duration) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run = %v, want nil", err)
		}
	case <-time.After(within):
		t.Fatalf("run did not stop within %v", within)
	}
}

func scrape(t *testing.T, url string) string {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// GracefulStop and Stop both wait for unfinished handshakes, 120s by default:
// one silent connection must not hold shutdown past Compose's 15s kill.
func TestRunStopsDespiteSilentConnection(t *testing.T) {
	conn, _, _, stop, done := start(t, miniredis.RunT(t).Addr(), "", io.Discard)
	silent, err := net.Dial("tcp", conn.Target())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = silent.Close() }()
	time.Sleep(100 * time.Millisecond) // let the server accept it
	stop()
	waitStopped(t, done, 8*time.Second)
}

// With Valkey hanging: the configured store timeout applies, the failure is
// counted, and a call in flight at SIGTERM still gets its answer.
func TestRunHungStoreAndDrain(t *testing.T) {
	hung, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hung.Close() })
	dialed := make(chan struct{}, 100)
	go func() {
		for {
			c, err := hung.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = c.Close() }) // accepted, never answered
			dialed <- struct{}{}
		}
	}()
	var logs bytes.Buffer // read only after run returns
	conn, metricsURL, _, stop, done := start(t, hung.Addr().String(), "store_timeout: 700ms\n", &logs)
	call := func() (time.Duration, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		begin := time.Now()
		resp, err := rlsv3.NewRateLimitServiceClient(conn).ShouldRateLimit(ctx, &rlsv3.RateLimitRequest{
			Domain: "d", Descriptors: []*commonv3.RateLimitDescriptor{{Entries: []*commonv3.RateLimitDescriptor_Entry{{Key: "k", Value: "v"}}}},
		})
		if err == nil && resp.OverallCode != rlsv3.RateLimitResponse_OK {
			t.Errorf("code = %v, want OK (fail open)", resp.OverallCode)
		}
		return time.Since(begin), err
	}
	if took, err := call(); err != nil || took < 600*time.Millisecond || took > 5*time.Second {
		t.Fatalf("call took %v, err %v; want about store_timeout (700ms)", took, err)
	}
	if body := scrape(t, metricsURL); !strings.Contains(body, "iv_store_errors_total{") {
		t.Error("the store failure was not counted")
	}

	for len(dialed) > 0 {
		<-dialed
	}
	inFlight := make(chan error, 1)
	go func() { _, err := call(); inFlight <- err }()
	select {
	case <-dialed: // the call has reached the store
	case <-time.After(5 * time.Second):
		t.Fatal("the second call never reached the store")
	}
	stop()
	if err := <-inFlight; err != nil {
		t.Errorf("in-flight call: %v, want it to finish during the drain", err)
	}
	waitStopped(t, done, 8*time.Second)
	// Two calls failed, but only the first is worth a line within 30s.
	if n := strings.Count(logs.String(), `"msg":"valkey check failed`); n != 1 || !strings.Contains(logs.String(), hung.Addr().String()) {
		t.Errorf("%d store warnings, want 1 naming the address:\n%s", n, logs.String())
	}
}

// blocker holds every call until released.
type blocker struct {
	rlsv3.UnimplementedRateLimitServiceServer
	started, release chan struct{}
}

func (b *blocker) ShouldRateLimit(context.Context, *rlsv3.RateLimitRequest) (*rlsv3.RateLimitResponse, error) {
	close(b.started)
	<-b.release
	return &rlsv3.RateLimitResponse{}, nil
}

func TestStopGRPC(t *testing.T) {
	for name, tc := range map[string]struct {
		timeout  time.Duration
		finish   bool // the in-flight call ends during the drain
		wantWarn bool
	}{"drains": {5 * time.Second, true, false}, "drain timeout": {50 * time.Millisecond, false, true}} {
		t.Run(name, func(t *testing.T) {
			b := &blocker{started: make(chan struct{}), release: make(chan struct{})}
			srv := grpc.NewServer()
			rlsv3.RegisterRateLimitServiceServer(srv, b)
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			go func() { _ = srv.Serve(ln) }()
			client := rlsv3.NewRateLimitServiceClient(dial(t, ln.Addr().String()))
			rpc := make(chan error, 1)
			go func() {
				_, err := client.ShouldRateLimit(context.Background(), &rlsv3.RateLimitRequest{})
				rpc <- err
			}()
			select {
			case <-b.started:
			case <-time.After(5 * time.Second):
				t.Fatal("the call never arrived")
			}
			if tc.finish {
				time.AfterFunc(50*time.Millisecond, func() { close(b.release) })
			} else {
				defer close(b.release)
			}
			var logs bytes.Buffer
			begin := time.Now()
			stopGRPC(srv, tc.timeout, slog.New(slog.NewJSONHandler(&logs, nil)))
			if took := time.Since(begin); took > 2*time.Second {
				t.Errorf("took %v", took)
			}
			if got := strings.Contains(logs.String(), "drain timeout"); got != tc.wantWarn {
				t.Errorf("drain timeout logged = %v, want %v", got, tc.wantWarn)
			}
			if err := <-rpc; (err == nil) != tc.finish {
				t.Errorf("in-flight call: err = %v, want finished = %v", err, tc.finish)
			}
		})
	}
}
