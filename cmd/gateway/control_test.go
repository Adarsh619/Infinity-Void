package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/Adarsh619/infinity-void/internal/keyhash"
	"github.com/Adarsh619/infinity-void/internal/node"
	"github.com/Adarsh619/infinity-void/internal/testport"
)

// controlPlane is a fake ivcontrol: it answers a poll once it has a snapshot
// that the node hasn't seen.
type controlPlane struct {
	*httptest.Server
	mu      sync.Mutex
	snap    *node.Snapshot
	reports []node.Report
}

func newControlPlane(t *testing.T) *controlPlane {
	c := &controlPlane{}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rep node.Report
		if err := json.NewDecoder(r.Body).Decode(&rep); err != nil || r.Header.Get("Authorization") != "Bearer NODEKEY" {
			t.Errorf("poll: %v, Authorization %q", err, r.Header.Get("Authorization"))
		}
		c.mu.Lock()
		c.reports = append(c.reports, rep)
		c.mu.Unlock()
		for r.Context().Err() == nil {
			c.mu.Lock()
			snap := c.snap
			c.mu.Unlock()
			if snap != nil && snap.ETag != rep.ETag {
				_ = json.NewEncoder(w).Encode(snap)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}))
	t.Cleanup(c.Close)
	return c
}

// Close also ends the polls that wait.
func (c *controlPlane) Close() {
	c.CloseClientConnections()
	c.Server.Close()
}

func (c *controlPlane) publish(t *testing.T, version int64, config string, keys ...string) {
	t.Helper()
	h, err := keyhash.New([]byte(keyhash.DevPepper))
	if err != nil {
		t.Fatal(err)
	}
	s := node.Snapshot{Kind: "gateway", Version: version, Config: config, PepperCheck: node.PepperCheck(h)}
	for _, k := range keys {
		s.Keys = append(s.Keys, node.Key{ID: strings.ToLower(k), Tenant: "t", Hash: h.Sum(k)})
	}
	s.ETag = s.Sum()
	c.mu.Lock()
	c.snap = &s
	c.mu.Unlock()
}

func (c *controlPlane) last() node.Report {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reports[len(c.reports)-1]
}

func (c *controlPlane) options(t *testing.T, stateDir string) options {
	t.Helper()
	t.Setenv(keyhash.EnvVar, keyhash.DevPepper)
	return options{control: node.Options{URL: c.URL, Name: "gw-1", StateDir: stateDir, Key: "NODEKEY"}}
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
	cp := newControlPlane(t)
	addr, metricsAddr := testport.Addr(t), testport.Addr(t)
	doc := func(listen, prefix string) string {
		return "listen: '" + listen + "'\nmetrics_listen: '" + metricsAddr + "'\nvalkey_addr: '" + miniredis.RunT(t).Addr() + "'\nstore_timeout: 1s\napi_keys_file: keys.yaml\nroutes:\n" +
			"  - {path_prefix: " + prefix + ", upstream: '" + up.URL + "', key: api_key, policy: {name: p, rate: 1000, period: 1s, burst: 1000}}\n"
	}
	first := doc(addr, "/a")
	cp.publish(t, 1, first, "K1", "K2")
	dir := t.TempDir()
	var logs bytes.Buffer // read only after run returns
	stop := startRun(t, cp.options(t, dir), &logs)
	url := "http://" + addr
	waitFor(t, "start", func() bool { return get(url+"/a", "K1") == 200 })
	if c := get(url+"/a", "OTHER"); c != 401 {
		t.Errorf("unknown key: %d, want 401", c)
	}

	cp.publish(t, 1, first, "K2") // K1 is revoked
	waitFor(t, "revocation", func() bool { return get(url+"/a", "K1") == 401 })
	if c := get(url+"/a", "K2"); c != 200 {
		t.Errorf("the other key: %d", c)
	}

	cp.publish(t, 2, "routes: [", "K2")
	waitFor(t, "error report", func() bool { r := cp.last(); return r.Error != "" && r.Version == 1 })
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
	cp.publish(t, 3, doc("127.0.0.1:1", "/b"), "K2")
	waitFor(t, "restart report", func() bool {
		r := cp.last()
		return r.Version == 3 && r.Error == "" && strings.Join(r.RestartRequired, ",") == "listen,valkey_addr"
	})
	if a, b := get(url+"/a", "K2"), get(url+"/b", "K2"); a != 404 || b != 200 {
		t.Errorf("after version 3: /a %d, /b %d; want 404 and 200", a, b)
	}
	cp.publish(t, 4, first, "K2")
	waitFor(t, "version 4", func() bool { r := cp.last(); return r.Version == 4 && len(r.RestartRequired) == 0 })

	cp.Close()
	if c := get(url+"/a", "K2"); c != 200 {
		t.Errorf("without the control plane: %d", c)
	}
	if err := stop(); err != nil {
		t.Errorf("run = %v, want nil", err)
	}
	if strings.Contains(logs.String(), "NODEKEY") {
		t.Error("the log contains the node key")
	}

	logs.Reset()
	stop = startRun(t, cp.options(t, dir), &logs)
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
	cp := newControlPlane(t)
	var logs bytes.Buffer
	stop := startRun(t, cp.options(t, t.TempDir()), &logs)
	waitFor(t, "first poll", func() bool { cp.mu.Lock(); defer cp.mu.Unlock(); return len(cp.reports) > 0 })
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
	cp := newControlPlane(t)
	cp.publish(t, 1, "listen: '"+busy.Addr().String()+"'\nvalkey_addr: '127.0.0.1:1'\nroutes: [{path_prefix: /, upstream: 'http://up:80', key: ip, policy: {name: p, rate: 1, period: 1s, burst: 1}}]\n")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := run(ctx, func() {}, cp.options(t, ""), slog.New(slog.DiscardHandler)); err == nil || ctx.Err() != nil {
		t.Errorf("run = %v, want the listener's error, and no hang", err)
	}
}

func TestRunModes(t *testing.T) {
	cp := newControlPlane(t)
	for name, tc := range map[string]struct {
		change func(*options)
		want   string
	}{
		"both":        {func(o *options) { o.config = "gateway.yaml" }, "-config"},
		"no node key": {func(o *options) { o.control.Key = "" }, "IV_NODE_KEY"},
	} {
		o := cp.options(t, "")
		tc.change(&o)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		if err := run(ctx, func() {}, o, slog.New(slog.DiscardHandler)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: run = %v, want an error about %s", name, err, tc.want)
		}
		cancel()
	}
}
