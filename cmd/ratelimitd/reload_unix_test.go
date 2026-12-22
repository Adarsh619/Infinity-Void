//go:build unix

package main

import (
	"bytes"
	"io"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/Adarsh619/infinity-void/internal/node/nodetest"
	"github.com/Adarsh619/infinity-void/internal/testport"
)

func TestRunReloadsOnSIGHUP(t *testing.T) {
	_, metricsURL, _, stop, done := start(t, miniredis.RunT(t).Addr(), "", io.Discard)
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); !strings.Contains(scrape(t, metricsURL), `result="success"`); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("SIGHUP did not reload the config")
		}
	}
	stop()
	waitStopped(t, done, 8*time.Second)
}

// syncBuffer lets the test read the log while the process writes it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// With a control plane there is no file to reload. SIGHUP must say so, even
// before the first config, and must not end the process.
func TestRunControlModeSIGHUP(t *testing.T) {
	cp := nodetest.New(t, "ratelimitd")
	var logs syncBuffer
	stop := startRun(t, controlOptions(t, cp, ""), &logs)
	waitFor(t, "first poll", func() bool { n, _ := cp.Polls(); return n > 0 })
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	const line = "config comes from the control plane"
	waitFor(t, "the log line", func() bool { return strings.Contains(logs.String(), line) })

	addr := testport.Addr(t)
	cp.Publish(1, "grpc_listen: '"+addr+"'\nvalkey_addr: '"+miniredis.RunT(t).Addr()+"'\n"+
		"domains: [{domain: d, descriptors: [{key: k, rate_limit: {unit: hour, requests_per_unit: 9}}]}]\n")
	allowed(t, dial(t, addr), "a", 1) // it serves now
	for n := 2; n < 10; n++ {
		if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "an answer to every SIGHUP", func() bool {
			return strings.Count(logs.String(), line) >= n || strings.Contains(logs.String(), "reload failed")
		})
	}
	if strings.Contains(logs.String(), "reload failed") {
		t.Errorf("SIGHUP tried to reload a file:\n%s", logs.String())
	}
	stop()
}
