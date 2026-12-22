//go:build integration && unix

package main

import (
	"bytes"
	"net/http"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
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

func TestRunReloadsAdminKeysOnSIGHUP(t *testing.T) {
	o := newOptions(t)
	t.Setenv("IV_DATABASE_URL", newURL(t))
	var logs syncBuffer
	stop := start(t, o, &logs)
	status := func(key string) int {
		got, _ := do(t, http.DefaultClient, "GET", "http://"+o.listen+"/v1/audit", key, "")
		return got
	}
	hup := func() {
		t.Helper()
		if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
	}

	writeAdminKeys(t, o.adminKeysFile, "NEWKEY")
	hup()
	for deadline := time.Now().Add(5 * time.Second); status("NEWKEY") != 200; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the new admin key was not loaded")
		}
	}
	if got := status(adminKey); got != 401 {
		t.Errorf("removed key = %d, want 401", got)
	}

	if err := os.WriteFile(o.adminKeysFile, []byte("keys: ["), 0o600); err != nil {
		t.Fatal(err)
	}
	hup()
	for deadline := time.Now().Add(5 * time.Second); !strings.Contains(logs.String(), "admin keys not reloaded"); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the broken file was not reported")
		}
	}
	if got := status("NEWKEY"); got != 200 {
		t.Errorf("after a broken file = %d, want the old keys to keep working", got)
	}
	if err := stop(); err != nil {
		t.Error(err)
	}
}
