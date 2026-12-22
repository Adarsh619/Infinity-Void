package limiter

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// logLines decodes the JSON log lines written so far.
func logLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if l == "" {
			continue
		}
		m := map[string]any{}
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	return out
}

func TestLogErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { // fake clock
		var buf bytes.Buffer
		report := LogErrors(slog.New(slog.NewJSONHandler(&buf, nil)), "store failed", 30*time.Second)

		report(errors.New("no such host"))
		if l := logLines(t, &buf); len(l) != 1 || l[0]["level"] != "WARN" || l[0]["msg"] != "store failed" || l[0]["err"] != "no such host" || l[0]["errors"] != 1.0 {
			t.Fatalf("first error: %v, want one WARN with the cause", l)
		}
		for range 100 {
			report(errors.New("no such host"))
		}
		time.Sleep(30*time.Second - 1)
		report(errors.New("no such host"))
		if l := logLines(t, &buf); len(l) != 1 {
			t.Fatalf("%d lines inside the interval, want 1", len(l))
		}
		time.Sleep(time.Nanosecond)
		report(errors.New("connection refused"))
		if l := logLines(t, &buf); len(l) != 2 || l[1]["errors"] != 102.0 || l[1]["err"] != "connection refused" {
			t.Fatalf("after the interval: %v, want 102 errors and the latest cause", l)
		}
	})
}

func TestLogErrorsConcurrent(t *testing.T) {
	var buf bytes.Buffer // slog's handler locks around writes
	report := LogErrors(slog.New(slog.NewJSONHandler(&buf, nil)), "store failed", time.Hour)
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() { report(errors.New("x")) })
	}
	wg.Wait()
	if l := logLines(t, &buf); len(l) != 1 {
		t.Fatalf("%d lines, want 1", len(l))
	}
}
