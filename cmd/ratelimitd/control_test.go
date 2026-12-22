package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	commonv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/common/ratelimit/v3"
	rlsv3 "github.com/envoyproxy/go-control-plane/envoy/service/ratelimit/v3"
	"google.golang.org/grpc"

	"github.com/Adarsh619/infinity-void/internal/keyhash"
	"github.com/Adarsh619/infinity-void/internal/node/nodetest"
	"github.com/Adarsh619/infinity-void/internal/testport"
)

func controlOptions(t *testing.T, cp *nodetest.ControlPlane, stateDir string) options {
	t.Helper()
	t.Setenv(keyhash.EnvVar, keyhash.DevPepper)
	return options{control: cp.Options(stateDir)}
}

// startRun runs the process; stop is what SIGTERM does.
func startRun(t *testing.T, o options, logs io.Writer) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() {
		err := run(ctx, func() {}, o, slog.New(slog.NewJSONHandler(logs, nil)))
		if ctx.Err() == nil {
			t.Errorf("run ended early: %v", err)
		}
		done <- err
	}()
	return func() {
		t.Helper()
		cancel()
		waitStopped(t, done, 12*time.Second)
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(12 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
	}
}

// allowed counts how many of n calls for one descriptor pass.
func allowed(t *testing.T, conn *grpc.ClientConn, value string, n int) (ok int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	for range n {
		resp, err := rlsv3.NewRateLimitServiceClient(conn).ShouldRateLimit(ctx, &rlsv3.RateLimitRequest{
			Domain: "d", Descriptors: []*commonv3.RateLimitDescriptor{{Entries: []*commonv3.RateLimitDescriptor_Entry{{Key: "k", Value: value}}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if resp.OverallCode == rlsv3.RateLimitResponse_OK {
			ok++
		}
	}
	return ok
}

// The whole process: start from the control plane, follow it, outlive it.
func TestRunFollowsControlPlane(t *testing.T) {
	cp := nodetest.New(t, "ratelimitd")
	addr, metricsAddr, valkeyAddr := testport.Addr(t), testport.Addr(t), miniredis.RunT(t).Addr()
	doc := func(listen, limit string) string {
		return "grpc_listen: '" + listen + "'\nmetrics_listen: '" + metricsAddr + "'\nvalkey_addr: '" + valkeyAddr + "'\nstore_timeout: 1s\n" +
			"domains: [{domain: d, descriptors: [{key: k, rate_limit: {unit: hour, requests_per_unit: " + limit + "}}]}]\n"
	}
	cp.Publish(1, doc(addr, "3"))
	dir := t.TempDir()
	var logs bytes.Buffer // read only after run returns
	stop := startRun(t, controlOptions(t, cp, dir), &logs)
	conn := dial(t, addr)
	if n := allowed(t, conn, "a", 5); n != 3 {
		t.Errorf("version 1 allows %d, want 3", n)
	}

	report := func(version int64, broken bool, restart string) func() bool {
		return func() bool {
			_, r := cp.Polls()
			return r.Version == version && (r.Error != "") == broken && strings.Join(r.RestartRequired, ",") == restart
		}
	}
	cp.Publish(2, "domains: [")
	waitFor(t, "error report", report(1, true, ""))
	if n := allowed(t, conn, "b", 5); n != 3 {
		t.Errorf("after a broken config: %d, want the old limit of 3", n)
	}
	if m := scrape(t, "http://"+metricsAddr+"/metrics"); !hasLine(m, "iv_config_reloads_total{", `result="failure"`, "} 1") {
		t.Error("the broken config isn't counted once as a failed reload")
	}
	cp.Publish(3, doc("127.0.0.1:1", "2"))
	waitFor(t, "restart report", report(3, false, "grpc_listen"))
	if n := allowed(t, conn, "c", 5); n != 2 {
		t.Errorf("version 3 allows %d, want 2", n)
	}
	cp.Publish(4, doc(addr, "1"))
	waitFor(t, "version 4", report(4, false, ""))
	if m := scrape(t, "http://"+metricsAddr+"/metrics"); !hasLine(m, "iv_config_reloads_total{", `result="success"`, "} 2") {
		t.Error("versions 3 and 4 aren't counted as two reloads")
	}

	cp.Close()
	if n := allowed(t, conn, "d", 5); n != 1 {
		t.Errorf("without the control plane: %d, want 1", n)
	}
	stop()
	if strings.Contains(logs.String(), nodetest.Key) {
		t.Error("the log contains the node key")
	}

	logs.Reset()
	stop = startRun(t, controlOptions(t, cp, dir), &logs)
	if n := allowed(t, dial(t, addr), "e", 5); n != 1 {
		t.Errorf("from the cache: %d, want 1", n)
	}
	stop()
	if !strings.Contains(logs.String(), "cached config") {
		t.Errorf("the log doesn't mention the cache:\n%s", logs.String())
	}
}

func hasLine(text string, prefix, middle, suffix string) bool {
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(l, prefix) && strings.Contains(l, middle) && strings.HasSuffix(l, suffix) {
			return true
		}
	}
	return false
}

// Without any config the process waits, and can still be stopped.
func TestRunWaitsForConfig(t *testing.T) {
	cp := nodetest.New(t, "ratelimitd")
	var logs bytes.Buffer
	stop := startRun(t, controlOptions(t, cp, t.TempDir()), &logs)
	waitFor(t, "first poll", func() bool { n, _ := cp.Polls(); return n > 0 })
	begin := time.Now()
	stop()
	if took := time.Since(begin); took > 2*time.Second || !strings.Contains(logs.String(), "stopped before a config arrived") {
		t.Errorf("stopped after %v; log:\n%s", took, logs.String())
	}
}

// A port that is taken ends the process, as in file mode. It is the metrics
// port because that one fails last, while the process follows the control plane.
func TestRunListenerFails(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = busy.Close() }()
	cp := nodetest.New(t, "ratelimitd")
	cp.Publish(1, "grpc_listen: '"+testport.Addr(t)+"'\nmetrics_listen: '"+busy.Addr().String()+"'\nvalkey_addr: '127.0.0.1:1'\n"+
		"domains: [{domain: d, descriptors: [{key: k, rate_limit: {unit: hour, requests_per_unit: 1}}]}]\n")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := run(ctx, func() {}, controlOptions(t, cp, ""), slog.New(slog.DiscardHandler)); err == nil || ctx.Err() != nil || !strings.Contains(err.Error(), "metrics_listen") {
		t.Errorf("run = %v, want the listener's error, and no hang", err)
	}
}

func TestRunModes(t *testing.T) {
	cp := nodetest.New(t, "ratelimitd")
	for name, tc := range map[string]struct {
		change func(*options)
		want   string
	}{
		"both":        {func(o *options) { o.config = "ratelimitd.yaml" }, "-config"},
		"no node key": {func(o *options) { o.control.Key = "" }, "IV_NODE_KEY"},
	} {
		o := controlOptions(t, cp, "")
		tc.change(&o)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		if err := run(ctx, func() {}, o, slog.New(slog.DiscardHandler)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: run = %v, want an error about %s", name, err, tc.want)
		}
		cancel()
	}
}

// Kubernetes must neither restart a pod that waits for its first config nor
// send traffic to one that waits or shuts down.
func TestHealthListener(t *testing.T) {
	hung, err := net.Listen("tcp", "127.0.0.1:0") // a store that never answers keeps a call in flight
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hung.Close() }()
	reached := make(chan struct{}, 100)
	go func() {
		for {
			c, err := hung.Accept()
			if err != nil {
				return
			}
			defer func() { _ = c.Close() }()
			reached <- struct{}{}
		}
	}()
	cp := nodetest.New(t, "ratelimitd")
	addr, health := testport.Addr(t), testport.Addr(t)
	o := controlOptions(t, cp, "")
	o.health = health
	stop := startRun(t, o, io.Discard)
	status := func(path string) int {
		resp, err := http.Get("http://" + health + path)
		if err != nil {
			return 0
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	waitFor(t, "first poll", func() bool { n, _ := cp.Polls(); return n > 0 })
	if h, r := status("/healthz"), status("/readyz"); h != 200 || r != 503 {
		t.Errorf("waiting for a config: /healthz %d, /readyz %d; want 200 and 503", h, r)
	}
	cp.Publish(1, "grpc_listen: '"+addr+"'\nvalkey_addr: '"+hung.Addr().String()+"'\nstore_timeout: 5s\n"+
		"domains: [{domain: d, descriptors: [{key: k, rate_limit: {unit: hour, requests_per_unit: 9}}]}]\n")
	waitFor(t, "ready", func() bool { return status("/readyz") == 200 })

	// The client below would wait for the port, so look at it directly.
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("ready, but: %v", err)
	}
	_ = c.Close()

	conn := dial(t, addr)
	passed := make(chan int, 1)
	go func() {
		n := 0
		defer func() { passed <- n }() // also when allowed fails
		n = allowed(t, conn, "a", 1)
	}()
	select {
	case <-reached: // the call is in flight
	case <-time.After(10 * time.Second):
		t.Fatal("the call never reached the store")
	}
	stopped := make(chan struct{})
	go func() { defer close(stopped); stop() }()
	waitFor(t, "not ready", func() bool { return status("/readyz") == 503 })
	if c := status("/healthz"); c != 200 {
		t.Errorf("draining: /healthz %d, want 200", c)
	}
	if n := <-passed; n != 1 {
		t.Error("the call in flight didn't get its answer")
	}
	<-stopped
}
