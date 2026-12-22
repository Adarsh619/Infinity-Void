package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func putCache(t *testing.T, dir string, content any) {
	t.Helper()
	b, ok := content.(string)
	if !ok {
		j, err := json.Marshal(content)
		if err != nil {
			t.Fatal(err)
		}
		b = string(j)
	}
	if err := os.WriteFile(filepath.Join(dir, "snapshot-gateway.json"), []byte(b), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestStartFromCache(t *testing.T) {
	otherKind, otherPepper := snap(t, 1), snap(t, 1)
	otherKind.Kind = "ratelimitd"
	otherPepper.PepperCheck = "x"
	for name, tc := range map[string]struct {
		cache  any
		refuse int64 // the version that try refuses
		first  func(*http.Request) (*http.Response, error)
		want   []int64       // the versions that try gets
		after  time.Duration // when Start returns; the control plane answers after 60s
	}{
		"hanging":      {snap(t, 1), 0, hang, []int64{1}, 5 * time.Second},
		"down":         {snap(t, 1), 0, func(*http.Request) (*http.Response, error) { return nil, errors.New("refused") }, []int64{1}, 5 * time.Second},
		"fetched":      {snap(t, 1), 0, func(*http.Request) (*http.Response, error) { return send(snap(t, 2)) }, []int64{2}, 0},
		"refused":      {snap(t, 1), 2, func(*http.Request) (*http.Response, error) { return send(snap(t, 2)) }, []int64{2, 1}, 0},
		"broken":       {`{"etag":"x"`, 0, hang, []int64{3}, 60 * time.Second},
		"other kind":   {otherKind, 0, hang, []int64{3}, 60 * time.Second},
		"other pepper": {otherPepper, 0, hang, []int64{3}, 60 * time.Second},
		"unusable":     {snap(t, 1), 1, hang, []int64{1, 3}, 60 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			putCache(t, dir, tc.cache)
			old := time.Now().Add(-48 * time.Hour)
			if err := os.Chtimes(filepath.Join(dir, "snapshot-gateway.json"), old, old); err != nil {
				t.Fatal(err)
			}
			synctest.Test(t, func(t *testing.T) {
				begin := time.Now()
				f := &fake{answer: func(n int, r *http.Request) (*http.Response, error) {
					if time.Since(begin) >= 60*time.Second {
						return send(snap(t, 3))
					}
					if n == 0 {
						return tc.first(r)
					}
					select {
					case <-time.After(time.Until(begin.Add(60 * time.Second))):
						return nil, errors.New("starting")
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
				}}
				s, logs := newSyncer(t, f, dir)
				var tried []int64
				if err := s.Start(t.Context(), func(s Snapshot) error {
					tried = append(tried, s.Version)
					if s.Version == tc.refuse {
						return errors.New("does not load")
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if fmt.Sprint(tried) != fmt.Sprint(tc.want) {
					t.Errorf("tried %v, want %v\n%s", tried, tc.want, logs)
				}
				if took := time.Since(begin); took < tc.after || took > tc.after+40*time.Second*min(1, tc.after/(6*time.Second)) {
					t.Errorf("Start took %v, want about %v", took, tc.after)
				}
				if usedCache := tc.want[len(tc.want)-1] == 1; usedCache != strings.Contains(logs.String(), `"saved_at"`) {
					t.Errorf("used the cache: %v; log:\n%s", usedCache, logs)
				}

				// What the node reports next.
				ctx, cancel := context.WithTimeout(t.Context(), 31*time.Second)
				defer cancel()
				n := len(f.polls)
				s.Run(ctx, func(Snapshot) ([]string, error) { return nil, nil })
				if len(f.polls) == n {
					t.Fatal("Run did not poll")
				}
				p := f.polls[n]
				if last := tc.want[len(tc.want)-1]; p.Version != last {
					t.Errorf("reports version %d, want %d", p.Version, last)
				}
				if p.ETag == "" {
					t.Error("reports no etag: it would fetch the same snapshot again")
				}
				if bad := name == "broken" || strings.HasPrefix(name, "other") || name == "unusable"; bad != strings.Contains(logs.String(), "cannot use the cached config") {
					t.Errorf("unusable cache %v; log:\n%s", bad, logs)
				}
				if name == "refused" && (p.ETag != snap(t, 2).ETag || !strings.Contains(p.Error, "does not load")) {
					t.Errorf("report = %+v, want the refused snapshot and why", p.Report)
				}
			})
		})
	}
}

func TestStartEndsWithContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Second)
		defer cancel()
		f := &fake{answer: func(_ int, r *http.Request) (*http.Response, error) { return hang(r) }}
		s, logs := newSyncer(t, f, "")
		begin := time.Now()
		if err := s.Start(ctx, accept); !errors.Is(err, context.DeadlineExceeded) || time.Since(begin) != 100*time.Second {
			t.Errorf("Start = %v after %v", err, time.Since(begin))
		}
		for _, want := range []string{"-state-dir", "waiting"} {
			if !strings.Contains(logs.String(), want) {
				t.Errorf("the log doesn't mention %q:\n%s", want, logs)
			}
		}
	})
}

func TestCacheWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "snapshot-gateway.json")
	cached := func() int64 {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var s Snapshot
		if err := json.Unmarshal(b, &s); err != nil {
			t.Fatal(err)
		}
		return s.Version
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		f := &fake{answer: func(n int, r *http.Request) (*http.Response, error) {
			if n < 3 {
				return send(snap(t, int64(n+1)))
			}
			cancel()
			return hold(r)
		}}
		s, _ := newSyncer(t, f, dir)
		if err := s.Start(ctx, func(Snapshot) error {
			if _, err := os.Stat(path); err == nil {
				t.Error("cached before it was accepted")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if v := cached(); v != 1 {
			t.Errorf("after Start the cache has version %d", v)
		}
		s.Run(ctx, func(s Snapshot) ([]string, error) {
			if s.Version == 3 {
				return nil, errors.New("no")
			}
			return nil, nil
		})
	})
	if v := cached(); v != 2 {
		t.Errorf("the cache has version %d, want 2: 3 was refused", v)
	}
	if fi, err := os.Stat(path); err != nil || (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600) {
		t.Errorf("mode %v, %v", fi.Mode(), err)
	}
	if es, _ := os.ReadDir(dir); len(es) != 1 {
		t.Errorf("files left: %v", es)
	}
}

// Whoever has the old file open must keep seeing the old content: that is what
// a crash halfway would leave behind.
func TestCacheIsReplacedNotRewritten(t *testing.T) {
	path := cachePath(t.TempDir(), "gateway")
	if err := writeCache(path, snap(t, 1)); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.SameFile(before, before) // on Windows this reads the file's identity now, not later
	if err := writeCache(path, snap(t, 2)); err != nil {
		t.Fatal(err)
	}
	if after, err := os.Stat(path); err != nil || os.SameFile(before, after) {
		t.Errorf("the old file was overwritten in place (%v)", err)
	}
}

// A full disk must not leave an old cache in place until the next change.
func TestCacheWriteFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "snapshot-gateway.json")
	if err := os.Mkdir(path, 0o700); err != nil { // can't be replaced by a file
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		f := &fake{answer: func(n int, r *http.Request) (*http.Response, error) {
			switch n {
			case 0:
				return send(snap(t, 1))
			case 3:
				if err := os.Remove(path); err != nil {
					t.Error(err)
				}
			case 5:
				cancel()
			}
			return hold(r)
		}}
		s, logs := newSyncer(t, f, dir)
		if err := s.Start(ctx, accept); err != nil {
			t.Fatal(err)
		}
		if es, _ := os.ReadDir(dir); len(es) != 1 {
			t.Errorf("files left: %v", es)
		}
		s.Run(ctx, func(Snapshot) ([]string, error) { return nil, nil })
		if n := strings.Count(logs.String(), "cannot write the config cache"); n != 1 || !strings.Contains(logs.String(), `"level":"WARN"`) {
			t.Errorf("%d warnings, want 1:\n%s", n, logs)
		}
	})
	if snap, _, err := readCache(path); err != nil || snap.Version != 1 {
		t.Errorf("the cache wasn't written later: %+v, %v", snap, err)
	}
}
