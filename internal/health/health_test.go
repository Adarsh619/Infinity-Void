package health

import (
	"io"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/Adarsh619/infinity-void/internal/testport"
)

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(b)
}

func TestStart(t *testing.T) {
	addr := testport.Addr(t)
	s, err := Start(addr)
	if err != nil {
		t.Fatal(err)
	}
	check := func(state string, want int, reason string) {
		t.Helper()
		if code, _ := get(t, "http://"+addr+"/healthz"); code != 200 {
			t.Errorf("%s: /healthz = %d, want 200", state, code)
		}
		if code, body := get(t, "http://"+addr+"/readyz"); code != want || !strings.Contains(body, reason) {
			t.Errorf("%s: /readyz = %d %q, want %d with %q", state, code, body, want, reason)
		}
	}
	check("at first", 503, "waiting for a config")
	s.Ready()
	check("serving", 200, "ok")
	s.NotReady("shutting down")
	check("draining", 503, "shutting down")
	if err := s.Close(); err != nil {
		t.Error(err)
	}
	if c, err := net.Dial("tcp", addr); err == nil {
		_ = c.Close()
		t.Error("still listening after Close")
	}
}

func TestStartOff(t *testing.T) {
	s, err := Start("")
	if err != nil {
		t.Fatal(err)
	}
	s.Ready()
	s.NotReady("x")
	if err := s.Close(); err != nil {
		t.Error(err)
	}
}

func TestStartPortTaken(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = busy.Close() }()
	if _, err := Start(busy.Addr().String()); err == nil || !strings.Contains(err.Error(), "-health-listen") {
		t.Errorf("err = %v, want one that names the flag", err)
	}
}
