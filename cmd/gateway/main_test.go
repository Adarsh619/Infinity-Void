package main

import (
	"bytes"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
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

func TestWarnDevPepper(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	warnDevPepper(log, "a-real-pepper-0123456789abcdef0123456789")
	if buf.Len() != 0 {
		t.Fatalf("warned for a real pepper: %q", buf.String())
	}
	warnDevPepper(log, devPepper)
	if !strings.Contains(buf.String(), `"level":"WARN"`) || strings.Contains(buf.String(), devPepper) {
		t.Fatalf("log = %q, want a WARN that does not print the pepper", buf.String())
	}
}
