//go:build unix

package main

import (
	"bytes"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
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
	cp := newControlPlane(t)
	var logs syncBuffer
	stop := startRun(t, cp.options(t, ""), &logs)
	waitFor(t, "first poll", func() bool { cp.mu.Lock(); defer cp.mu.Unlock(); return len(cp.reports) > 0 })
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the log line", func() bool { return strings.Contains(logs.String(), "config comes from the control plane") })
	if err := stop(); err != nil {
		t.Error(err)
	}
}
