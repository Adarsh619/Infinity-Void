package node

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/Adarsh619/infinity-void/internal/keyhash"
	"github.com/Adarsh619/infinity-void/internal/limiter"
	"github.com/Adarsh619/infinity-void/internal/obs"
)

const (
	firstFetch  = 5 * time.Second  // how long Start prefers the control plane over the cache
	pollTimeout = 35 * time.Second // the control plane answers within 25s
	minInterval = time.Second      // between the starts of two polls, whatever the answers are
	maxBackoff  = 30 * time.Second
	maxSnapshot = 64 << 20
	maxError    = 1000 // bytes of an error in a report
)

// Options say how to reach the control plane.
type Options struct {
	URL            string // empty = run from files
	AllowPlaintext bool
	Name, StateDir string
	Key            string // from IV_NODE_KEY
}

// AddFlags registers the control plane flags on fs. The result is complete
// once fs has been parsed.
func AddFlags(fs *flag.FlagSet) *Options {
	o := &Options{Key: os.Getenv("IV_NODE_KEY")}
	host, _ := os.Hostname() // New reports an empty name
	fs.StringVar(&o.URL, "control-url", "", "take config from the ivcontrol at this URL instead of -config (needs IV_NODE_KEY)")
	fs.BoolVar(&o.AllowPlaintext, "control-allow-plaintext", false, "allow an http:// -control-url beyond loopback")
	fs.StringVar(&o.Name, "node-name", host, "this node's name in the control plane's list")
	fs.StringVar(&o.StateDir, "state-dir", "", "directory for the last good config, used if the control plane is down at startup; one per node")
	return o
}

// Syncer keeps one node in step with the control plane. Its methods must not
// be called concurrently.
type Syncer struct {
	url, key string
	kind     string
	cache    string // file; "" = none
	h        *keyhash.Hasher
	m        *obs.Metrics
	log      *slog.Logger
	client   *http.Client
	// Both are throttled: an outage or a full disk may last for days.
	logError, logCacheError func(error)

	report    Report    // sent with the next poll
	unsaved   *Snapshot // applied, but not in the cache yet
	notBefore time.Time
	backoff   time.Duration
	failing   bool
}

// New checks o. Its errors contain neither the URL nor the key.
func New(o Options, kind string, h *keyhash.Hasher, m *obs.Metrics, log *slog.Logger) (*Syncer, error) {
	u, err := url.Parse(o.URL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" {
		return nil, errors.New("-control-url must be an http:// or https:// URL")
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, errors.New("-control-url must not contain a user name, password, query or fragment")
	}
	if host := u.Hostname(); u.Scheme == "http" && !o.AllowPlaintext && host != "localhost" && !net.ParseIP(host).IsLoopback() {
		return nil, errors.New("-control-url must use https://, because it carries the node key; use -control-allow-plaintext only on a private network")
	}
	if o.Key == "" || strings.ContainsAny(o.Key, " \t\r\n") {
		return nil, errors.New("-control-url needs a node key in IV_NODE_KEY, without spaces or line breaks")
	}
	if !ValidName(o.Name) {
		return nil, errors.New("-node-name must be 1 to 253 letters, digits, . _ or -")
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	// HTTP/1.1 only: after a timeout, HTTP/2 would send the next poll over the
	// same connection, even if a firewall has dropped it.
	tr.Protocols = new(http.Protocols)
	tr.Protocols.SetHTTP1(true)
	// The copied TLS config still offers HTTP/2, and ivcontrol would then choose it.
	tr.TLSClientConfig = &tls.Config{NextProtos: []string{"http/1.1"}}
	s := &Syncer{
		url: u.JoinPath("v1/nodes/poll").String(), key: o.Key, kind: kind, h: h, m: m, log: log,
		logError:      limiter.LogErrors(log, "polling the control plane failed", 30*time.Second),
		logCacheError: limiter.LogErrors(log, "cannot write the config cache: a restart during an outage would use an older one, or none", 10*time.Minute),
		client: &http.Client{
			Transport: tr,
			// Never followed: the node key is for the configured host only.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		report:  Report{Kind: kind, Node: o.Name},
		backoff: minInterval,
	}
	if o.StateDir == "" {
		log.Warn("no -state-dir: this node can't start while the control plane is down")
		return s, nil
	}
	if fi, err := os.Stat(o.StateDir); err != nil || !fi.IsDir() {
		return nil, errors.New("-state-dir must be an existing directory")
	}
	s.cache = cachePath(o.StateDir, kind)
	return s, nil
}

// Start returns once try has accepted a snapshot. It asks the control plane
// first, for a short time, then uses the cache, then waits for the control
// plane. It returns an error only when ctx ends.
func (s *Syncer) Start(ctx context.Context, try func(Snapshot) error) error {
	apply := func(snap Snapshot) ([]string, error) { return nil, try(snap) }
	first, cancel := context.WithTimeout(ctx, firstFetch)
	snap := s.next(first)
	cancel()
	if snap != nil && s.use(*snap, apply) {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if snap == nil && !s.failing { // next says nothing when its context ends
		s.failed(ctx, errors.New("no answer within 5s"))
	}
	if s.startFromCache(try) {
		return nil
	}
	s.log.Warn("no usable config yet: waiting for the control plane")
	for {
		snap := s.next(ctx)
		if snap == nil {
			return ctx.Err()
		}
		if s.use(*snap, apply) {
			return nil
		}
	}
}

// Run polls until ctx ends and passes each new snapshot to apply. If apply
// fails, the node must go on running what it has.
func (s *Syncer) Run(ctx context.Context, apply func(Snapshot) (restartRequired []string, err error)) {
	for {
		snap := s.next(ctx)
		if snap == nil {
			return
		}
		s.use(*snap, apply)
	}
}

// next polls until there is a new snapshot; nil means that ctx has ended.
func (s *Syncer) next(ctx context.Context) *Snapshot {
	for {
		wait := time.NewTimer(time.Until(s.notBefore))
		select {
		case <-ctx.Done():
			wait.Stop()
			return nil
		case <-wait.C:
		}
		begin := time.Now()
		snap, err := s.poll(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			s.failed(ctx, err)
			continue
		}
		if s.failing {
			s.log.Info("the control plane answers again")
		}
		s.failing, s.backoff, s.notBefore = false, minInterval, begin.Add(minInterval)
		if snap != nil {
			s.m.ControlPoll(ctx, "changed")
			return snap
		}
		s.m.ControlPoll(ctx, "unchanged")
		s.save() // if it failed before
	}
}

// failed records a failed poll and sets the time of the next one.
func (s *Syncer) failed(ctx context.Context, err error) {
	s.m.ControlPoll(ctx, "error")
	s.logError(err)
	s.failing = true
	// Random, so that the nodes don't all come back at the same moment.
	s.notBefore = time.Now().Add(s.backoff/2 + rand.N(s.backoff/2))
	s.backoff = min(2*s.backoff, maxBackoff)
}

// save writes the running snapshot to the cache, unless it is there already.
func (s *Syncer) save() {
	if s.cache == "" || s.unsaved == nil {
		return
	}
	if err := writeCache(s.cache, *s.unsaved); err != nil {
		s.logCacheError(err)
		return
	}
	s.unsaved = nil
}

var codeRe = regexp.MustCompile(`^[a-z_]{1,40}$`)

// poll asks once. It returns nil without an error if nothing changed. Errors
// don't quote the answer: it may contain key hashes or repeat our key.
func (s *Syncer) poll(ctx context.Context) (*Snapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, pollTimeout)
	defer cancel()
	body, err := json.Marshal(s.report)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("cannot build the request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.key)
	resp, err := s.client.Do(req)
	if err != nil {
		s.client.CloseIdleConnections() // the next poll must not reuse a dead one
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // without the URL
		}
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusNoContent:
		return nil, nil
	case http.StatusOK:
	default:
		var e struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&e)
		if !codeRe.MatchString(e.Error) {
			e.Error = ""
		}
		return nil, errors.New(strings.TrimSpace(fmt.Sprintf("the control plane answered %d %s", resp.StatusCode, e.Error)))
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxSnapshot+1))
	if err != nil {
		return nil, fmt.Errorf("reading the snapshot: %w", err)
	}
	if len(raw) > maxSnapshot {
		return nil, fmt.Errorf("the snapshot is larger than %d MiB", maxSnapshot>>20)
	}
	var snap Snapshot
	if json.Unmarshal(raw, &snap) != nil || snap.ETag == "" {
		return nil, errors.New("the control plane's answer is not a complete snapshot")
	}
	if snap.ETag == s.report.ETag {
		return nil, errors.New("the control plane sent the snapshot this node already has")
	}
	return &snap, nil
}

// check refuses snapshots that aren't meant for this node.
func (s *Syncer) check(snap Snapshot) error {
	if snap.Kind != s.kind {
		return fmt.Errorf("the snapshot is not for a %s", s.kind)
	}
	if snap.PepperCheck != PepperCheck(s.h) {
		return fmt.Errorf("%s differs from the control plane's: no API key would work", keyhash.EnvVar)
	}
	return nil
}

// use applies snap and prepares the next report. A snapshot that can't be used
// isn't fetched again, because the report carries its ETag.
func (s *Syncer) use(snap Snapshot, apply func(Snapshot) ([]string, error)) bool {
	s.report.ETag = snap.ETag
	err := s.check(snap)
	var restart []string
	if err == nil {
		restart, err = apply(snap)
	} else {
		s.m.Reload(context.Background(), false) // apply counts its own failures
	}
	if err != nil {
		s.log.Error("cannot use the control plane's config", "version", snap.Version, "running", s.report.Version, "err", err)
		msg := strings.ReplaceAll(err.Error(), "\x00", "") // Postgres can't store it
		s.report.Error = strings.ToValidUTF8(msg[:min(len(msg), maxError)], "")
		return false
	}
	s.report.Version, s.report.Error, s.report.RestartRequired = snap.Version, "", restart
	s.log.Info("running the control plane's config", "version", snap.Version, "keys", len(snap.Keys))
	s.unsaved = &snap
	s.save()
	return true
}

func (s *Syncer) startFromCache(try func(Snapshot) error) bool {
	if s.cache == "" {
		return false
	}
	snap, saved, err := readCache(s.cache)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err == nil {
		err = s.check(snap)
	}
	if err == nil {
		err = try(snap)
	}
	if err != nil {
		s.log.Error("cannot use the cached config", "err", err)
		return false
	}
	s.report.Version = snap.Version
	if s.report.ETag == "" { // otherwise it names the fetched snapshot that was refused
		s.report.ETag = snap.ETag
	}
	s.log.Warn("running the cached config: changes since then, revoked keys too, are missing until the control plane answers",
		"version", snap.Version, "saved_at", saved, "age", time.Since(saved).Round(time.Second).String())
	return true
}
