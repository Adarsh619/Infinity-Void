//go:build unix

package main

import (
	"io"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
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
