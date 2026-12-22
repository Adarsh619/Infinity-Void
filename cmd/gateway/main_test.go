package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Adarsh619/infinity-void/internal/keyhash"
)

// serve starts s on a free port and returns the Serve error channel and address.
func serve(t *testing.T, s *http.Server) (<-chan error, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() { errc <- s.Serve(ln) }()
	return errc, ln.Addr().String()
}

func TestShutdownStopsEveryServer(t *testing.T) {
	a, b := &http.Server{}, &http.Server{}
	ea, _ := serve(t, a)
	eb, _ := serve(t, b)
	if err := shutdown([]*http.Server{a, b}, time.Second, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("shutdown = %v", err)
	}
	for _, e := range []<-chan error{ea, eb} {
		if err := <-e; !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("Serve = %v, want ErrServerClosed", err)
		}
	}
}

// A request that outlives the drain is cut off, logged, and not an error (exit 0).
func TestShutdownDrainTimeout(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	started := make(chan struct{})
	s := &http.Server{Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(started)
		<-release
	})}
	_, addr := serve(t, s)
	go func() { _, _ = http.Get("http://" + addr) }()
	<-started
	var buf bytes.Buffer
	begin := time.Now()
	if err := shutdown([]*http.Server{s}, 50*time.Millisecond, slog.New(slog.NewJSONHandler(&buf, nil))); err != nil {
		t.Fatalf("shutdown = %v, want nil on drain timeout", err)
	}
	if time.Since(begin) > time.Second || !strings.Contains(buf.String(), "drain timeout") {
		t.Fatalf("took %v, log %q", time.Since(begin), buf.String())
	}
}

// A wrong valkey_addr with fail-open lets everything through, so the log has
// to say what is wrong, and not once per request.
func TestRunLogsWhyValkeyFails(t *testing.T) {
	free := func() string {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ln.Close() }()
		return ln.Addr().String()
	}
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer up.Close()
	addr, wrong := free(), free()
	cfg := filepath.Join(t.TempDir(), "gateway.yaml")
	yaml := "listen: '" + addr + "'\nvalkey_addr: '" + wrong + "'\nroutes:\n" +
		"  - {path_prefix: /, upstream: '" + up.URL + "', key: ip, policy: {name: p, rate: 1000, period: 1s, burst: 1000}}\n"
	if err := os.WriteFile(cfg, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(keyhash.EnvVar, keyhash.DevPepper)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var logs bytes.Buffer // read only after run returns
	done := make(chan error, 1)
	go func() { done <- run(ctx, func() {}, options{config: cfg}, slog.New(slog.NewJSONHandler(&logs, nil))) }()

	// Longer than a refused connect takes on Windows (~2s).
	served := 0
	for deadline := time.Now().Add(3500 * time.Millisecond); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if resp, err := http.Get("http://" + addr); err == nil {
			_ = resp.Body.Close()
			served++
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if served < 5 {
		t.Fatalf("only %d requests served", served)
	}
	for _, msg := range []string{`"msg":"valkey check failed`, `"msg":"cannot connect to valkey"`} {
		if n := strings.Count(logs.String(), msg); n != 1 {
			t.Errorf("%s logged %d times for %d requests, want 1", msg, n, served)
		}
	}
	if !strings.Contains(logs.String(), "refused") || !strings.Contains(logs.String(), wrong) {
		t.Errorf("the log names neither cause nor address:\n%s", logs.String())
	}
}
