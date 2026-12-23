package node

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/Adarsh619/infinity-void/internal/keyhash"
	"github.com/Adarsh619/infinity-void/internal/obs"
)

const nodeKey = "NODEKEYFORTESTS"

func newHasher(t *testing.T, pepper string) *keyhash.Hasher {
	t.Helper()
	h, err := keyhash.New([]byte(pepper + strings.Repeat("x", 32)))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// snap is a valid snapshot of version v, for nodes with the pepper "a".
func snap(t *testing.T, v int64) Snapshot {
	t.Helper()
	s := Snapshot{Kind: "gateway", Version: v, Config: fmt.Sprintf("v: %d", v), PepperCheck: PepperCheck(newHasher(t, "a")),
		Keys: []Key{{ID: "app", Tenant: "acme", Hash: strings.Repeat("ab", 32)}}}
	s.ETag = s.Sum()
	return s
}

// poll is one request that the fake control plane got.
type poll struct {
	Report
	at time.Time
}

// fake is a control plane. answer gets the number of the poll, from 0.
type fake struct {
	t      *testing.T
	polls  []poll
	answer func(n int, r *http.Request) (*http.Response, error)
}

func (f *fake) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != "POST" || r.URL.Path != "/v1/nodes/poll" || r.Header.Get("Authorization") != "Bearer "+nodeKey {
		f.t.Errorf("request = %s %s, Authorization %q", r.Method, r.URL, r.Header.Get("Authorization"))
	}
	p := poll{at: time.Now()}
	if err := json.NewDecoder(r.Body).Decode(&p.Report); err != nil {
		f.t.Error(err)
	}
	f.polls = append(f.polls, p)
	return f.answer(len(f.polls)-1, r)
}

func reply(status int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func send(s Snapshot) (*http.Response, error) {
	b, _ := json.Marshal(s)
	return reply(200, string(b))
}

// hold waits as long as a real control plane without news.
func hold(r *http.Request) (*http.Response, error) {
	select {
	case <-time.After(25 * time.Second):
		return reply(204, "")
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
}

func hang(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}

func newSyncer(t *testing.T, f *fake, stateDir string) (*Syncer, *bytes.Buffer) {
	t.Helper()
	var logs bytes.Buffer
	f.t = t
	s, err := New(Options{URL: "https://control.test", Name: "gw-1", StateDir: stateDir, Key: nodeKey}, "gateway",
		newHasher(t, "a"), nil, slog.New(slog.NewJSONHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	s.client.Transport = f
	return s, &logs
}

func accept(Snapshot) error { return nil }

func TestNewRejects(t *testing.T) {
	good := Options{URL: "https://control.test", Name: "gw", Key: nodeKey, StateDir: t.TempDir()}
	for name, tc := range map[string]struct {
		change func(*Options)
		ok     bool
	}{
		"https":              {func(*Options) {}, true},
		"path":               {func(o *Options) { o.URL = "https://x/control/" }, true},
		"loopback":           {func(o *Options) { o.URL = "http://127.0.0.1:8090" }, true},
		"loopback v6":        {func(o *Options) { o.URL = "http://[::1]:8090" }, true},
		"localhost":          {func(o *Options) { o.URL = "http://localhost:8090" }, true},
		"plaintext allowed":  {func(o *Options) { o.URL, o.AllowPlaintext = "http://ivcontrol:8090", true }, true},
		"no cache":           {func(o *Options) { o.StateDir = "" }, true},
		"plaintext":          {func(o *Options) { o.URL = "http://10.0.0.5" }, false},
		"lookalike":          {func(o *Options) { o.URL = "http://localhost.example.com" }, false},
		"scheme":             {func(o *Options) { o.URL, o.AllowPlaintext = "ftp://x", true }, false},
		"no host":            {func(o *Options) { o.URL = "https://" }, false},
		"no scheme":          {func(o *Options) { o.URL = "SECRETPW:8090" }, false},
		"user":               {func(o *Options) { o.URL = "https://u:SECRETPW@x" }, false},
		"query":              {func(o *Options) { o.URL = "https://x?token=SECRETPW" }, false},
		"empty query":        {func(o *Options) { o.URL = "https://x?" }, false},
		"fragment":           {func(o *Options) { o.URL = "https://x#SECRETPW" }, false},
		"unparsable":         {func(o *Options) { o.URL = "https://u:SECRETPW@x:port" }, false},
		"no key":             {func(o *Options) { o.Key = "" }, false},
		"key with a newline": {func(o *Options) { o.Key = nodeKey + "\n" }, false},
		"name":               {func(o *Options) { o.Name = "a b" }, false},
		"no name":            {func(o *Options) { o.Name = "" }, false},
		"no such state dir":  {func(o *Options) { o.StateDir = filepath.Join(o.StateDir, "missing") }, false},
	} {
		o := good
		tc.change(&o)
		_, err := New(o, "gateway", newHasher(t, "a"), nil, slog.New(slog.DiscardHandler))
		if (err == nil) != tc.ok {
			t.Errorf("%s: err = %v", name, err)
		}
		if err != nil && (strings.Contains(err.Error(), "SECRETPW") || strings.Contains(err.Error(), nodeKey)) {
			t.Errorf("%s: the error leaks: %v", name, err)
		}
	}
}

func TestAddFlags(t *testing.T) {
	t.Setenv("IV_NODE_KEY", nodeKey)
	fs := flag.NewFlagSet("x", flag.ContinueOnError)
	o := AddFlags(fs)
	if o.URL != "" || o.Name == "" || o.Key != nodeKey {
		t.Errorf("defaults: URL %q, name %q", o.URL, o.Name)
	}
	if err := fs.Parse([]string{"-control-url", "https://x", "-control-allow-plaintext", "-node-name", "n", "-state-dir", "d"}); err != nil {
		t.Fatal(err)
	}
	if *o != (Options{URL: "https://x", AllowPlaintext: true, Name: "n", StateDir: "d", Key: nodeKey}) {
		t.Errorf("options = %+v", *o)
	}
	var help bytes.Buffer
	fs.SetOutput(&help)
	fs.PrintDefaults()
	if strings.Contains(help.String(), nodeKey) {
		t.Error("the help shows the node key")
	}
}

func TestSyncerFollows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		f := &fake{answer: func(n int, r *http.Request) (*http.Response, error) {
			switch n {
			case 0:
				return send(snap(t, 1))
			case 1:
				time.Sleep(10 * time.Second) // then something changes
				return send(snap(t, 2))
			case 3:
				cancel()
			}
			return hold(r)
		}}
		s, _ := newSyncer(t, f, "")
		var tried, applied []int64
		if err := s.Start(ctx, func(s Snapshot) error { tried = append(tried, s.Version); return nil }); err != nil {
			t.Fatal(err)
		}
		s.Run(ctx, func(s Snapshot) ([]string, error) {
			applied = append(applied, s.Version)
			return []string{"listen"}, nil
		})
		if fmt.Sprint(tried, applied) != "[1] [2]" {
			t.Errorf("tried %v, applied %v; want 1, then 2", tried, applied)
		}
		for i, want := range []Report{
			{Kind: "gateway", Node: "gw-1"},
			{Kind: "gateway", Node: "gw-1", ETag: snap(t, 1).ETag, Version: 1},
			{Kind: "gateway", Node: "gw-1", ETag: snap(t, 2).ETag, Version: 2, RestartRequired: []string{"listen"}},
			{Kind: "gateway", Node: "gw-1", ETag: snap(t, 2).ETag, Version: 2, RestartRequired: []string{"listen"}},
		} {
			if got := f.polls[i].Report; fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
				t.Errorf("poll %d = %+v, want %+v", i, got, want)
			}
		}
		if d := f.polls[3].at.Sub(f.polls[2].at); d != 25*time.Second {
			t.Errorf("polled again %v after an unchanged poll began, want at once after 25s", d)
		}
	})
}

func TestSyncerBadSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		f := &fake{answer: func(n int, r *http.Request) (*http.Response, error) {
			switch n {
			case 0, 1:
				return send(snap(t, int64(n+1)))
			case 4:
				return send(snap(t, 3))
			case 5:
				cancel()
			}
			return hold(r)
		}}
		s, logs := newSyncer(t, f, "")
		if err := s.Start(ctx, accept); err != nil {
			t.Fatal(err)
		}
		var applied []int64
		s.Run(ctx, func(s Snapshot) ([]string, error) {
			applied = append(applied, s.Version)
			if s.Version == 2 {
				return nil, errors.New("route /x\x00: " + strings.Repeat("é", 600))
			}
			return nil, nil
		})
		if fmt.Sprint(applied) != "[2 3]" {
			t.Errorf("applied %v, want 2 once, then 3", applied)
		}
		for i := 2; i <= 4; i++ {
			p := f.polls[i]
			if p.ETag != snap(t, 2).ETag || p.Version != 1 || !strings.HasPrefix(p.Error, "route /x: é") || len(p.Error) > 1000 || strings.Contains(p.Error, "\ufffd") {
				t.Errorf("poll %d = %+v, want version 1, the etag of 2 and its error", i, p.Report)
			}
		}
		if p := f.polls[5]; p.Version != 3 || p.Error != "" {
			t.Errorf("after version 3: %+v", p.Report)
		}
		if !strings.Contains(logs.String(), "route /x") {
			t.Errorf("the refusal isn't logged:\n%s", logs)
		}
	})
}

// Whatever a broken control plane or proxy answers, the node must not spin.
func TestSyncerNeverSpins(t *testing.T) {
	for name, answer := range map[string]func(n int) (*http.Response, error){
		"same etag":     func(int) (*http.Response, error) { return send(snap(t, 1)) },
		"always new":    func(n int) (*http.Response, error) { return send(snap(t, int64(n+1))) },
		"immediate 204": func(int) (*http.Response, error) { return reply(204, "") },
		"immediate 500": func(int) (*http.Response, error) { return reply(500, "") },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := &fake{answer: func(n int, _ *http.Request) (*http.Response, error) {
					if n == 0 {
						return send(snap(t, 1))
					}
					return answer(n)
				}}
				s, _ := newSyncer(t, f, "")
				if err := s.Start(t.Context(), accept); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				s.Run(ctx, func(Snapshot) ([]string, error) { return nil, nil })
				if n := len(f.polls); n > 125 || n < 3 {
					t.Errorf("%d polls in a minute", n)
				}
			})
		})
	}
}

func TestSyncerOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var firstWaits [2][]time.Duration
		for i := range firstWaits {
			ctx, cancel := context.WithCancel(t.Context())
			begin := time.Now()
			recovered := 0
			f := &fake{}
			f.answer = func(n int, r *http.Request) (*http.Response, error) {
				switch {
				case n == 0:
					return send(snap(t, 1))
				case time.Since(begin) < 10*time.Minute:
					return nil, errors.New("connection refused")
				case recovered == 0:
					recovered = n
					return send(snap(t, 2))
				case n == recovered+1: // a second outage, a short one
					return nil, errors.New("connection refused")
				}
				cancel()
				return hold(r)
			}
			s, logs := newSyncer(t, f, "")
			if err := s.Start(ctx, accept); err != nil {
				t.Fatal(err)
			}
			applied := 0
			s.Run(ctx, func(s Snapshot) ([]string, error) { applied++; return nil, nil })
			if applied != 1 {
				t.Errorf("applied %d snapshots, want only the one after the outage", applied)
			}
			for n := 2; n <= recovered; n++ {
				wait := f.polls[n].at.Sub(f.polls[n-1].at)
				limit := min(time.Second<<(n-2), 30*time.Second)
				if n > 10 {
					limit = 30 * time.Second
				}
				if wait < limit/2 || wait > limit {
					t.Errorf("wait %d = %v, want %v to %v", n-1, wait, limit/2, limit)
				}
				firstWaits[i] = append(firstWaits[i], wait)
			}
			if wait := f.polls[recovered+1].at.Sub(f.polls[recovered].at); wait > time.Second {
				t.Errorf("after the recovery it waited %v", wait)
			}
			if wait := f.polls[recovered+2].at.Sub(f.polls[recovered+1].at); wait > time.Second {
				t.Errorf("a new outage begins with a wait of %v, want the back-off to start over", wait)
			}
			var last time.Time
			lines, back := 0, 0
			for _, l := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
				var e struct {
					Time     time.Time
					Msg, Err string
				}
				if err := json.Unmarshal([]byte(l), &e); err != nil {
					t.Fatal(err)
				}
				switch {
				case strings.Contains(e.Msg, "polling the control plane failed"):
					if lines++; lines > 1 && e.Time.Sub(last) < 30*time.Second || !strings.Contains(e.Err, "connection refused") {
						t.Errorf("line %q, %v after the last", l, e.Time.Sub(last))
					}
					last = e.Time
				case strings.Contains(e.Msg, "again"):
					back++
				}
			}
			if lines < 5 || lines > 21 || back != 1 {
				t.Errorf("%d error lines and %d about the recovery in 10 minutes", lines, back)
			}
		}
		if fmt.Sprint(firstWaits[0]) == fmt.Sprint(firstWaits[1]) {
			t.Error("two nodes wait exactly as long: they would all come back at once")
		}
	})
}

// The control plane may accept a connection and then go silent.
func TestSyncerHungPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		f := &fake{answer: func(n int, r *http.Request) (*http.Response, error) {
			switch n {
			case 0:
				return send(snap(t, 1))
			case 2:
				cancel()
			}
			return hang(r)
		}}
		s, _ := newSyncer(t, f, "")
		if err := s.Start(ctx, accept); err != nil {
			t.Fatal(err)
		}
		s.Run(ctx, func(Snapshot) ([]string, error) { return nil, nil })
		if d := f.polls[2].at.Sub(f.polls[1].at); d < 35*time.Second || d > 36*time.Second {
			t.Errorf("gave up after %v, want 35s and a short wait", d)
		}
	})
}

func TestSyncerPepperMismatch(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	m, err := obs.NewMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		bad := snap(t, 1)
		bad.PepperCheck = PepperCheck(newHasher(t, "other"))
		f := &fake{answer: func(n int, r *http.Request) (*http.Response, error) {
			if n == 0 {
				return send(bad)
			}
			return hold(r)
		}}
		s, logs := newSyncer(t, f, "")
		s.m = m
		if err := s.Start(ctx, func(Snapshot) error { t.Error("try called"); return nil }); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Start = %v, want the context's error", err)
		}
		if p := f.polls[1]; !strings.Contains(p.Error, "IV_KEY_PEPPER") || p.ETag != bad.ETag || p.Version != 0 {
			t.Errorf("report = %+v", p.Report)
		}
		if !strings.Contains(logs.String(), "IV_KEY_PEPPER") {
			t.Errorf("log:\n%s", logs)
		}
	})
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	for _, m := range rm.ScopeMetrics[0].Metrics {
		if m.Name == "iv_config_reloads_total" {
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				if v, _ := dp.Attributes.Value("result"); (dp.Value == 1) != (v.AsString() == "failure") {
					t.Errorf("%s = %d, want one failure and no success", v.AsString(), dp.Value)
				}
			}
			return
		}
	}
	t.Error("the refusal isn't counted as a failed reload")
}

func TestSyncerWrongKind(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
		defer cancel()
		other := snap(t, 1)
		other.Kind = "ratelimitd"
		f := &fake{answer: func(int, *http.Request) (*http.Response, error) { return send(other) }}
		s, _ := newSyncer(t, f, "")
		if err := s.Start(ctx, func(Snapshot) error { t.Error("try called"); return nil }); err == nil {
			t.Error("Start accepted a snapshot of the other kind")
		}
	})
}

func TestSyncerPath(t *testing.T) {
	for in, want := range map[string]string{
		"https://x":           "https://x/v1/nodes/poll",
		"https://x/":          "https://x/v1/nodes/poll",
		"https://x/control":   "https://x/control/v1/nodes/poll",
		"https://x/control/":  "https://x/control/v1/nodes/poll",
		"https://[2001::1]:9": "https://[2001::1]:9/v1/nodes/poll",
	} {
		s, err := New(Options{URL: in, Name: "gw", Key: nodeKey}, "gateway", newHasher(t, "a"), nil, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		if s.url != want {
			t.Errorf("%s polls %s, want %s", in, s.url, want)
		}
	}
}

// A firewall may drop a connection without a word. The next poll must open a
// new one instead of waiting on the dead one again.
func TestSyncerLeavesDeadConnection(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	srv.EnableHTTP2 = true // as ivcontrol offers it
	srv.StartTLS()
	defer srv.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	var dead atomic.Bool // the first connection; later ones work
	go func() {
		for first := true; ; first = false {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			b, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				_ = c.Close()
				return
			}
			pipe := func(dst, src net.Conn, first bool) {
				defer func() { _ = dst.Close() }()
				buf := make([]byte, 32<<10)
				for {
					n, err := src.Read(buf)
					if err != nil {
						return
					}
					if !first || !dead.Load() {
						_, _ = dst.Write(buf[:n])
					}
				}
			}
			go pipe(b, c, first)
			go pipe(c, b, first)
		}
	}()
	s, err := New(Options{URL: "https://" + ln.Addr().String(), Name: "gw", Key: nodeKey}, "gateway", newHasher(t, "a"), nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	// Only the roots: replacing the whole config once hid that it offered HTTP/2.
	s.client.Transport.(*http.Transport).TLSClientConfig.RootCAs = pool
	poll := func(d time.Duration) error {
		ctx, cancel := context.WithTimeout(t.Context(), d)
		defer cancel()
		_, err := s.poll(ctx)
		return err
	}
	if err := poll(10 * time.Second); err != nil {
		t.Fatal(err)
	}
	dead.Store(true)
	if err := poll(300 * time.Millisecond); err == nil {
		t.Fatal("the dead connection answered")
	}
	if err := poll(10 * time.Second); err != nil {
		t.Errorf("the poll after the failure: %v, want a new connection", err)
	}
}

// An answer that stops halfway is a network problem, not a broken server.
func TestSyncerCutOffAnswer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"etag":"x",`)
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	s, err := New(Options{URL: srv.URL, Name: "gw", Key: nodeKey}, "gateway", newHasher(t, "a"), nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if _, err := s.poll(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("poll = %v, want the timeout", err)
	}
}

func TestSyncerMetrics(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	m, err := obs.NewMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		f := &fake{answer: func(n int, r *http.Request) (*http.Response, error) {
			switch n {
			case 1:
				return send(snap(t, 1))
			case 2:
				return nil, errors.New("refused")
			case 4:
				cancel()
			case 0:
				return hang(r) // Start gives up on it after 5s
			}
			return hold(r)
		}}
		s, logs := newSyncer(t, f, "")
		s.m = m
		if err := s.Start(ctx, accept); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(logs.String(), "no answer within 5s") || !strings.Contains(logs.String(), "answers again") {
			t.Errorf("a control plane that hangs at the start isn't logged:\n%s", logs)
		}
		s.Run(ctx, func(Snapshot) ([]string, error) { return nil, nil })
	})
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, m := range rm.ScopeMetrics[0].Metrics {
		if m.Name == "iv_control_polls_total" {
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				v, _ := dp.Attributes.Value("result")
				got[v.AsString()] = dp.Value
			}
		}
	}
	if fmt.Sprint(got) != "map[changed:1 error:2 unchanged:1]" {
		t.Errorf("iv_control_polls_total = %v, want 1 changed, 2 errors, 1 unchanged", got)
	}
}

func TestSyncerNoRedirect(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the redirect was followed") }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect) // 307 would repeat the POST
	}))
	defer srv.Close()
	s, err := New(Options{URL: srv.URL, Name: "gw", Key: nodeKey}, "gateway", newHasher(t, "a"), nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.poll(t.Context()); err == nil || !strings.Contains(err.Error(), "307") {
		t.Errorf("poll = %v, want an error with the status", err)
	}
}

func TestSyncerErrorsOmitSecrets(t *testing.T) {
	hash := strings.Repeat("ab", 32)
	var handle http.HandlerFunc
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handle(w, r) }))
	defer srv.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := "http://" + ln.Addr().String()
	_ = ln.Close()
	answer := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, strings.ReplaceAll(body, "KEY", r.Header.Get("Authorization")))
		}
	}
	for name, tc := range map[string]struct {
		url    string
		handle http.HandlerFunc
		want   string
	}{
		"401":           {srv.URL, answer(401, `{"error":"unauthorized","detail":"KEY"}`), "401 unauthorized"},
		"403":           {srv.URL, answer(403, `{"error":"forbidden"}`), "403 forbidden"},
		"404":           {srv.URL, answer(404, `{"error":"no_active_config"}`), "404 no_active_config"},
		"503":           {srv.URL, answer(503, `{"error":"store_unavailable"}`), "503 store_unavailable"},
		"proxy page":    {srv.URL, answer(502, `<html>KEY`), "502"},
		"echoing proxy": {srv.URL, answer(502, `{"error":"KEY"}`), "502"},
		"not JSON":      {srv.URL, answer(200, `"`+hash+`" KEY`), "snapshot"},
		"wrong type":    {srv.URL, answer(200, `{"keys":"`+hash+`"}`), "snapshot"},
		"no etag":       {srv.URL, answer(200, `{"keys":[{"hash":"`+hash+`"}]}`), "snapshot"},
		"closed port":   {closed, nil, "refused"},
	} {
		handle = tc.handle
		s, err := New(Options{URL: tc.url, Name: "gw", Key: nodeKey}, "gateway", newHasher(t, "a"), nil, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.poll(t.Context())
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want an error with %q", name, err, tc.want)
			continue
		}
		if strings.Contains(err.Error(), nodeKey) || strings.Contains(err.Error(), hash) {
			t.Errorf("%s: the error leaks: %v", name, err)
		}
	}
}
