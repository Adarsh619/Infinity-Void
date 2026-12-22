//go:build unix

package main

import (
	"bytes"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/Adarsh619/infinity-void/internal/node/nodetest"
)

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
	cp := nodetest.New(t, "gateway")
	var logs syncBuffer
	stop := startRun(t, controlOptions(t, cp, ""), &logs)
	waitFor(t, "first poll", func() bool { n, _ := cp.Polls(); return n > 0 })
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the log line", func() bool { return strings.Contains(logs.String(), "config comes from the control plane") })
	if err := stop(); err != nil {
		t.Error(err)
	}
}
