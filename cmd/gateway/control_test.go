package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/Adarsh619/infinity-void/internal/keyhash"
	"github.com/Adarsh619/infinity-void/internal/node/nodetest"
	"github.com/Adarsh619/infinity-void/internal/testport"
)

func controlOptions(t *testing.T, cp *nodetest.ControlPlane, stateDir string) options {
	t.Helper()
	t.Setenv(keyhash.EnvVar, keyhash.DevPepper)
	return options{control: cp.Options(stateDir)}
}

// startRun runs the gateway; stop is what SIGTERM does.
func startRun(t *testing.T, o options, logs io.Writer) (stop func() error) {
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
	return func() error {
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(12 * time.Second):
			t.Fatal("run did not stop")
			return nil
		}
	}
}

func get(url, key string) int {
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("X-API-Key", key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(12 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
	}
}

// The whole gateway: start from the control plane, follow it, outlive it.
func TestRunFollowsControlPlane(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer up.Close()
	cp := nodetest.New(t, "gateway")
	addr, metricsAddr := testport.Addr(t), testport.Addr(t)
	doc := func(listen, prefix string) string {
		return "listen: '" + listen + "'\nmetrics_listen: '" + metricsAddr + "'\nvalkey_addr: '" + miniredis.RunT(t).Addr() + "'\nstore_timeout: 1s\napi_keys_file: keys.yaml\nroutes:\n" +
			"  - {path_prefix: " + prefix + ", upstream: '" + up.URL + "', key: api_key, policy: {name: p, rate: 1000, period: 1s, burst: 1000}}\n"
	}
	first := doc(addr, "/a")
	cp.Publish(1, first, "K1", "K2")
	dir := t.TempDir()
	var logs bytes.Buffer // read only after run returns
	stop := startRun(t, controlOptions(t, cp, dir), &logs)
	url := "http://" + addr
	waitFor(t, "start", func() bool { return get(url+"/a", "K1") == 200 })
	if c := get(url+"/a", "OTHER"); c != 401 {
		t.Errorf("unknown key: %d, want 401", c)
	}

	cp.Publish(1, first, "K2") // K1 is revoked
	waitFor(t, "revocation", func() bool { return get(url+"/a", "K1") == 401 })
	if c := get(url+"/a", "K2"); c != 200 {
		t.Errorf("the other key: %d", c)
	}

	cp.Publish(2, "routes: [", "K2")
	waitFor(t, "error report", func() bool { _, r := cp.Polls(); return r.Error != "" && r.Version == 1 })
	if c := get(url+"/a", "K2"); c != 200 {
		t.Errorf("after a broken config: %d, want the old one to run", c)
	}
	resp, err := http.Get("http://" + metricsAddr + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	metrics, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !regexp.MustCompile(`(?m)^iv_config_reloads_total\{.*result="failure".*\} 1$`).Match(metrics) {
		t.Error("the broken config isn't counted once as a failed reload")
	}
	cp.Publish(3, doc("127.0.0.1:1", "/b"), "K2")
	waitFor(t, "restart report", func() bool {
		_, r := cp.Polls()
		return r.Version == 3 && r.Error == "" && strings.Join(r.RestartRequired, ",") == "listen,valkey_addr"
	})
	if a, b := get(url+"/a", "K2"), get(url+"/b", "K2"); a != 404 || b != 200 {
		t.Errorf("after version 3: /a %d, /b %d; want 404 and 200", a, b)
	}
	cp.Publish(4, first, "K2")
	waitFor(t, "version 4", func() bool { _, r := cp.Polls(); return r.Version == 4 && len(r.RestartRequired) == 0 })

	cp.Close()
	if c := get(url+"/a", "K2"); c != 200 {
		t.Errorf("without the control plane: %d", c)
	}
	if err := stop(); err != nil {
		t.Errorf("run = %v, want nil", err)
	}
	if strings.Contains(logs.String(), nodetest.Key) {
		t.Error("the log contains the node key")
	}

	logs.Reset()
	stop = startRun(t, controlOptions(t, cp, dir), &logs)
	waitFor(t, "start from the cache", func() bool { return get(url+"/a", "K2") == 200 })
	if c := get(url+"/a", "K1"); c != 401 {
		t.Errorf("a key revoked before the outage: %d, want 401", c)
	}
	if err := stop(); err != nil {
		t.Errorf("run = %v, want nil", err)
	}
	if !strings.Contains(logs.String(), "cached config") {
		t.Errorf("the log doesn't mention the cache:\n%s", logs.String())
	}
}

// Without any config the gateway waits, and can still be stopped.
func TestRunWaitsForConfig(t *testing.T) {
	cp := nodetest.New(t, "gateway")
	var logs bytes.Buffer
	stop := startRun(t, controlOptions(t, cp, t.TempDir()), &logs)
	waitFor(t, "first poll", func() bool { n, _ := cp.Polls(); return n > 0 })
	begin := time.Now()
	if err := stop(); err != nil || time.Since(begin) > 2*time.Second {
		t.Errorf("run = %v after %v, want nil at once", err, time.Since(begin))
	}
	if !strings.Contains(logs.String(), "stopped before a config arrived") {
		t.Errorf("the log doesn't say how it ended:\n%s", logs.String())
	}
}

// A port that is taken ends the process, as in file mode.
func TestRunListenerFails(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = busy.Close() }()
	cp := nodetest.New(t, "gateway")
	cp.Publish(1, "listen: '"+busy.Addr().String()+"'\nvalkey_addr: '127.0.0.1:1'\nroutes: [{path_prefix: /, upstream: 'http://up:80', key: ip, policy: {name: p, rate: 1, period: 1s, burst: 1}}]\n")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := run(ctx, func() {}, controlOptions(t, cp, ""), slog.New(slog.DiscardHandler)); err == nil || ctx.Err() != nil || !strings.Contains(err.Error(), "listen: ") {
		t.Errorf("run = %v, want the listener's error, and no hang", err)
	}
}

func TestRunModes(t *testing.T) {
	cp := nodetest.New(t, "gateway")
	for name, tc := range map[string]struct {
		change func(*options)
		want   string
	}{
		"both":        {func(o *options) { o.config = "gateway.yaml" }, "-config"},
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
	arrived, release := make(chan struct{}), make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/a/slow" {
			close(arrived)
			<-release
		}
	}))
	defer up.Close()
	finish := sync.OnceFunc(func() { close(release) })
	defer finish() // or up.Close waits forever after a failure
	cp := nodetest.New(t, "gateway")
	addr, health := testport.Addr(t), testport.Addr(t)
	o := controlOptions(t, cp, "")
	o.health = health
	stop := startRun(t, o, io.Discard)
	ready := func() int { return get("http://"+health+"/readyz", "") }
	alive := func() int { return get("http://"+health+"/healthz", "") }

	waitFor(t, "first poll", func() bool { n, _ := cp.Polls(); return n > 0 })
	if h, r := alive(), ready(); h != 200 || r != 503 {
		t.Errorf("waiting for a config: /healthz %d, /readyz %d; want 200 and 503", h, r)
	}
	cp.Publish(1, "listen: '"+addr+"'\nvalkey_addr: '"+miniredis.RunT(t).Addr()+"'\nstore_timeout: 1s\nroutes: [{path_prefix: /a, upstream: '"+up.URL+"', key: ip, policy: {name: p, rate: 100, period: 1s, burst: 100}}]\n")
	waitFor(t, "ready", func() bool { return ready() == 200 })
	if c := get("http://"+addr+"/a", ""); c != 200 {
		t.Errorf("ready, but a request gets %d", c)
	}

	slow := make(chan int, 1)
	go func() { slow <- get("http://"+addr+"/a/slow", "") }()
	<-arrived
	stopped := make(chan error, 1)
	go func() { stopped <- stop() }()
	waitFor(t, "not ready", func() bool { return ready() == 503 })
	if c := alive(); c != 200 {
		t.Errorf("draining: /healthz %d, want 200", c)
	}
	finish()
	if c := <-slow; c != 200 {
		t.Errorf("the request in flight got %d", c)
	}
	if err := <-stopped; err != nil {
		t.Error(err)
	}
}

func TestHealthListenerFileMode(t *testing.T) {
	addr, health := testport.Addr(t), testport.Addr(t)
	cfg := filepath.Join(t.TempDir(), "gateway.yaml")
	yaml := "listen: '" + addr + "'\nvalkey_addr: '127.0.0.1:1'\nroutes: [{path_prefix: /a, upstream: 'http://up:80', key: ip, policy: {name: p, rate: 1, period: 1s, burst: 1}}]\n"
	if err := os.WriteFile(cfg, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(keyhash.EnvVar, keyhash.DevPepper)
	stop := startRun(t, options{config: cfg, health: health}, io.Discard)
	waitFor(t, "ready", func() bool { return get("http://"+health+"/readyz", "") == 200 })
	if c := get("http://"+addr+"/none", ""); c != 404 {
		t.Errorf("ready, but a request gets %d", c)
	}
	if err := stop(); err != nil {
		t.Error(err)
	}
}
