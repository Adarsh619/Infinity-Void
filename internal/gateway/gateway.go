// Package gateway is the data-plane HTTP handler: it matches a route,
// derives the rate-limit key, asks the limiter, and proxies allowed requests.
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"path"
	"sort"
	"strings"
	"time"

	"go.opentelemetry.io/otel/propagation"

	"github.com/Adarsh619/infinity-void/internal/config"
	"github.com/Adarsh619/infinity-void/internal/headers"
	"github.com/Adarsh619/infinity-void/internal/keyhash"
	"github.com/Adarsh619/infinity-void/internal/keystore"
	"github.com/Adarsh619/infinity-void/internal/limiter"
	"github.com/Adarsh619/infinity-void/internal/obs"
)

// Options carries the gateway's dependencies beyond config and limiter.
type Options struct {
	Hasher    *keyhash.Hasher // required: hashes keys and client IPs
	Keys      *keystore.Store // required if any route keys on api_key or tenant
	Preauth   limiter.Limiter // required if cfg.Preauth is set (main passes a local.Local)
	Metrics   *obs.Metrics    // optional; nil = no metrics
	AccessLog *slog.Logger    // optional; nil = no access log
	// Propagator, if set, injects the request's trace context upstream
	// (main sets it only when tracing is on).
	Propagator propagation.TextMapPropagator
}

type route struct {
	cfg    config.Route
	header string // header name when keyed by header:<Name>
	proxy  *httputil.ReverseProxy
}

type handler struct {
	routes        []route // longest prefix first
	trusted       []netip.Prefix
	lim           limiter.Limiter
	opts          Options
	preauthPolicy *limiter.Policy
	hdrMode       headers.Mode
	transport     http.RoundTripper
}

// Upstream timeouts. responseHeaderTimeout is a variable so tests can shorten it.
var responseHeaderTimeout = 30 * time.Second

const dialTimeout = 5 * time.Second

func newTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = (&net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}).DialContext
	t.ResponseHeaderTimeout = responseHeaderTimeout
	return t
}

const apiKeyHeader = "X-API-Key"

// New builds the gateway handler for cfg using l to decide each request.
func New(cfg *config.Config, l limiter.Limiter, o Options) (http.Handler, error) {
	if o.Hasher == nil {
		return nil, errors.New("gateway: Options.Hasher is required")
	}
	if cfg.Preauth != nil && o.Preauth == nil {
		return nil, errors.New("gateway: preauth is configured but Options.Preauth is nil")
	}
	h := &handler{lim: l, opts: o, preauthPolicy: cfg.Preauth, hdrMode: headers.Mode(cfg.RateLimitHeaders)}
	if h.hdrMode == "" {
		h.hdrMode = headers.Legacy
	}
	h.transport = newTransport()
	for _, s := range cfg.TrustedProxies {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return nil, fmt.Errorf("gateway: trusted proxy %q: %w", s, err)
		}
		h.trusted = append(h.trusted, p)
	}
	for _, rc := range cfg.Routes {
		target, err := url.Parse(rc.Upstream)
		if err != nil {
			return nil, fmt.Errorf("gateway: route %s: %w", rc.PathPrefix, err)
		}
		if (rc.Key == "api_key" || rc.Key == "tenant") && o.Keys == nil {
			return nil, fmt.Errorf("gateway: route %s: key %q needs Options.Keys", rc.PathPrefix, rc.Key)
		}
		header, _ := strings.CutPrefix(rc.Key, "header:")
		h.routes = append(h.routes, route{cfg: rc, header: header, proxy: h.newProxy(target)})
	}
	sort.SliceStable(h.routes, func(i, j int) bool {
		return len(h.routes[i].cfg.PathPrefix) > len(h.routes[j].cfg.PathPrefix)
	})
	return h, nil
}

func (h *handler) newProxy(target *url.URL) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{Transport: h.transport, Rewrite: func(pr *httputil.ProxyRequest) {
		pr.SetURL(target)
		// Rewrite starts with X-Forwarded-* removed. Keep the inbound chain
		// only when it came from a trusted proxy, then append the peer.
		peer, ok := parseRemote(pr.In.RemoteAddr)
		trusted := ok && isTrusted(peer, h.trusted)
		if trusted {
			if xff := pr.In.Header.Values("X-Forwarded-For"); len(xff) > 0 {
				pr.Out.Header["X-Forwarded-For"] = xff
			}
		}
		pr.SetXForwarded()
		if trusted { // the original scheme/host as the edge proxy saw them
			for _, k := range []string{"X-Forwarded-Proto", "X-Forwarded-Host"} {
				if v := pr.In.Header.Get(k); v != "" {
					pr.Out.Header.Set(k, v)
				}
			}
		}
		if h.opts.Propagator != nil {
			h.opts.Propagator.Inject(pr.In.Context(), propagation.HeaderCarrier(pr.Out.Header))
		}
		// Identity headers come only from the gateway, and a client-chosen
		// "real" IP is never passed on: drop them, including "_" spellings
		// that CGI/WSGI/PHP/Rails treat as "-".
		for k := range pr.Out.Header {
			if lk := strings.ReplaceAll(strings.ToLower(k), "_", "-"); strings.HasPrefix(lk, "x-iv-") || lk == "x-real-ip" {
				delete(pr.Out.Header, k)
			}
		}
		if id, ok := pr.In.Context().Value(identityKey{}).(keystore.Key); ok {
			pr.Out.Header.Set("X-IV-Key-Id", id.ID)
			pr.Out.Header.Set("X-IV-Tenant", id.Tenant)
		}
	},
		// Only the gateway speaks for rate limits: drop the upstream's own.
		ModifyResponse: func(resp *http.Response) error {
			for k := range resp.Header {
				if lk := strings.ToLower(k); strings.HasPrefix(lk, "x-ratelimit-") || lk == "ratelimit" || lk == "ratelimit-policy" {
					delete(resp.Header, k)
				}
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if h.opts.AccessLog != nil {
				h.opts.AccessLog.LogAttrs(r.Context(), slog.LevelWarn, "upstream error",
					slog.String("upstream", target.Host), slog.String("error", err.Error()))
			}
			writeError(w, http.StatusBadGateway, "upstream_unavailable")
		},
	}
}

type identityKey struct{}

const (
	// maxKeyLen caps header-derived keys; they become part of Valkey key names.
	maxKeyLen = 256
	// maxBodyBytes caps request bodies (STRIDE DoS).
	// shortcut: one global cap; make it per-route config in Phase 2.
	maxBodyBytes = 10 << 20
)

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	// MaxBytesReader must get the server's own writer: only that lets it tell
	// the server to close the connection when the cap is hit.
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes) // also caps chunked bodies
	sw := &statusWriter{ResponseWriter: w}
	info := reqInfo{route: "none"}
	outcome := ""
	// Deferred so a panic (ReverseProxy aborts with http.ErrAbortHandler when
	// the upstream dies mid-body) is still counted and logged, then re-raised.
	defer func() {
		if outcome == "" {
			outcome = info.outcome
		}
		if outcome != "" {
			h.observe(r, sw.code(), outcome, info, time.Since(start))
		}
	}()
	outcome = h.serve(sw, r, &info)
}

// reqInfo is what serve learns about a request for metrics and logs.
type reqInfo struct {
	route   string // matched path prefix, or "none"
	keyID   string // authenticated key id, if any
	outcome string // set before proxying, for requests that panic mid-proxy
}

// serve handles one request and returns its outcome (obs.Outcome*).
func (h *handler) serve(w http.ResponseWriter, r *http.Request, info *reqInfo) string {
	if !canonical(r.URL.Path) {
		writeError(w, http.StatusBadRequest, "bad_path")
		return obs.OutcomeBadRequest
	}
	if r.ContentLength > maxBodyBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "body_too_large")
		return obs.OutcomeBadRequest
	}
	ipKey := h.opts.Hasher.Sum(ClientIP(r, h.trusted))
	shadowed := false // a shadow policy would have denied: serve anyway, outcome shadow_limited
	// Pre-auth runs before routing so key guessing on any path is counted.
	if h.preauthPolicy != nil {
		d, err := h.opts.Preauth.Allow(context.WithoutCancel(r.Context()), ipKey, *h.preauthPolicy, 1)
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "limiter_unavailable")
			return obs.OutcomeLimiterError
		}
		switch {
		case d.Allowed:
		case h.preauthPolicy.Shadow:
			shadowed = true
			h.opts.Metrics.ShadowDenial(r.Context(), h.preauthPolicy.Name)
		default:
			headers.WriteTooMany(w, h.hdrMode, *h.preauthPolicy, d)
			return obs.OutcomePreauthLimited
		}
	}

	rt := h.match(r.URL.Path)
	if rt == nil {
		writeError(w, http.StatusNotFound, "no_route")
		return obs.OutcomeNoRoute
	}
	info.route = rt.cfg.PathPrefix

	key := ipKey
	switch rt.cfg.Key {
	case "ip":
	case "api_key", "tenant":
		id, status, code := h.authenticate(r)
		if code != "" {
			writeError(w, status, code)
			if status == http.StatusUnauthorized {
				return obs.OutcomeUnauthorized
			}
			return obs.OutcomeBadRequest
		}
		info.keyID = id.ID
		key = id.ID
		if rt.cfg.Key == "tenant" {
			key = id.Tenant
		}
		r = r.WithContext(context.WithValue(r.Context(), identityKey{}, id))
	default: // header:<Name>
		v := r.Header.Get(rt.header)
		if v == "" {
			writeError(w, http.StatusUnauthorized, "missing_api_key")
			return obs.OutcomeUnauthorized
		}
		if len(v) > maxKeyLen {
			writeError(w, http.StatusBadRequest, "api_key_too_long")
			return obs.OutcomeBadRequest
		}
		key = h.opts.Hasher.Sum(v)
	}

	t0 := time.Now()
	// A client hang-up must not abort a half-done limiter call; the store
	// call has its own timeout.
	d, err := h.lim.Allow(context.WithoutCancel(r.Context()), key, rt.cfg.Policy, 1)
	h.opts.Metrics.LimiterDuration(r.Context(), info.route, time.Since(t0))
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "limiter_unavailable")
		return obs.OutcomeLimiterError
	}
	routeShadow := !d.Allowed && rt.cfg.Policy.Shadow
	if routeShadow {
		shadowed = true
		h.opts.Metrics.ShadowDenial(r.Context(), rt.cfg.Policy.Name)
	} else if !d.Allowed {
		headers.WriteTooMany(w, h.hdrMode, rt.cfg.Policy, d)
		if d.Remaining < 0 { // Tiered's marker: store down and the policy fails closed
			return obs.OutcomeLimiterError
		}
		return obs.OutcomeRateLimited
	}
	if d.Allowed && d.Remaining < 0 { // Tiered admitted without counters: the store failed open
		h.opts.Metrics.FailOpen(r.Context(), info.route)
	}
	outcome := obs.OutcomeAllowed
	if shadowed {
		outcome = obs.OutcomeShadowLimited
	}
	if !routeShadow { // hide only a shadow policy's headers; an enforced route limit keeps its own
		headers.Write(w.Header(), h.hdrMode, rt.cfg.Policy, d)
	}
	info.outcome = outcome
	rt.proxy.ServeHTTP(w, r)
	return outcome
}

// observe records the request's metric and access log line. The log never
// holds a key, hash, query string or full client IP.
func (h *handler) observe(r *http.Request, status int, outcome string, info reqInfo, d time.Duration) {
	h.opts.Metrics.Request(r.Context(), info.route, outcome)
	if h.opts.AccessLog == nil {
		return
	}
	attrs := []slog.Attr{
		slog.String("method", r.Method),
		slog.String("path", r.URL.Path),
		slog.String("route", info.route),
		slog.Int("status", status),
		slog.String("outcome", outcome),
		slog.Float64("duration_ms", float64(d.Microseconds())/1000),
		slog.String("client", obs.TruncateIP(ClientIP(r, h.trusted))),
	}
	if info.keyID != "" {
		attrs = append(attrs, slog.String("key_id", info.keyID))
	}
	h.opts.AccessLog.LogAttrs(r.Context(), slog.LevelInfo, "request", attrs...)
}

// statusWriter records the response status for metrics and logs.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (s *statusWriter) WriteHeader(code int) {
	if s.status == 0 && code >= 200 { // 1xx (e.g. 103) is informational, not the status
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach Flush etc. (ReverseProxy streaming).
func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func (s *statusWriter) code() int {
	if s.status == 0 {
		return http.StatusOK
	}
	return s.status
}

// authenticate resolves X-API-Key to a known, active key. On failure it
// returns the HTTP status and error code to send.
func (h *handler) authenticate(r *http.Request) (keystore.Key, int, string) {
	vals := r.Header.Values(apiKeyHeader)
	switch {
	case len(vals) > 1:
		return keystore.Key{}, http.StatusBadRequest, "multiple_api_keys"
	case len(vals) == 0 || vals[0] == "":
		return keystore.Key{}, http.StatusUnauthorized, "missing_api_key"
	case len(vals[0]) > maxKeyLen:
		return keystore.Key{}, http.StatusBadRequest, "api_key_too_long"
	}
	id, ok := h.opts.Keys.Lookup(h.opts.Hasher.Sum(vals[0]))
	if !ok {
		return keystore.Key{}, http.StatusUnauthorized, "invalid_api_key"
	}
	return id, 0, ""
}

// match returns the longest route whose prefix matches path on a segment
// boundary: /api matches /api and /api/x, never /apix.
func (h *handler) match(path string) *route {
	for i := range h.routes {
		p := h.routes[i].cfg.PathPrefix
		if path == p || strings.HasPrefix(path, strings.TrimSuffix(p, "/")+"/") {
			return &h.routes[i]
		}
	}
	return nil
}

// canonical reports whether p has no "." / ".." / empty segments. Such paths
// could match a lenient prefix here and be normalised by the upstream into a
// stricter route or outside the prefix, so they are rejected, not rewritten.
func canonical(p string) bool {
	if !strings.HasPrefix(p, "/") { // relative paths ("." etc.) are never canonical
		return false
	}
	clean := path.Clean(p)
	if strings.HasSuffix(p, "/") && clean != "/" {
		clean += "/"
	}
	return clean == p
}

func writeError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code})
}
