// Package gateway is the data-plane HTTP handler: it matches a route,
// derives the rate-limit key, asks the limiter, and proxies allowed requests.
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"path"
	"sort"
	"strings"

	"github.com/Adarsh619/infinity-void/internal/config"
	"github.com/Adarsh619/infinity-void/internal/headers"
	"github.com/Adarsh619/infinity-void/internal/keyhash"
	"github.com/Adarsh619/infinity-void/internal/keystore"
	"github.com/Adarsh619/infinity-void/internal/limiter"
)

// Options carries the gateway's dependencies beyond config and limiter.
type Options struct {
	Hasher  *keyhash.Hasher // required: hashes keys and client IPs
	Keys    *keystore.Store // required if any route keys on api_key or tenant
	Preauth limiter.Limiter // required if cfg.Preauth is set (main passes a local.Local)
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
	h := &handler{lim: l, opts: o, preauthPolicy: cfg.Preauth}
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
	return &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) {
		pr.SetURL(target)
		// Rewrite starts with X-Forwarded-For removed. Keep the inbound chain
		// only when it came from a trusted proxy, then append the peer.
		if peer, ok := parseRemote(pr.In.RemoteAddr); ok && isTrusted(peer, h.trusted) {
			if xff := pr.In.Header.Values("X-Forwarded-For"); len(xff) > 0 {
				pr.Out.Header["X-Forwarded-For"] = xff
			}
		}
		pr.SetXForwarded()
		// Identity headers come only from the gateway: drop any the client sent,
		// including "_" spellings that CGI/WSGI/PHP/Rails treat as "-".
		for k := range pr.Out.Header {
			if strings.HasPrefix(strings.ReplaceAll(strings.ToLower(k), "_", "-"), "x-iv-") {
				delete(pr.Out.Header, k)
			}
		}
		if id, ok := pr.In.Context().Value(identityKey{}).(keystore.Key); ok {
			pr.Out.Header.Set("X-IV-Key-Id", id.ID)
			pr.Out.Header.Set("X-IV-Tenant", id.Tenant)
		}
	}}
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
	if !canonical(r.URL.Path) {
		writeError(w, http.StatusBadRequest, "bad_path")
		return
	}
	if r.ContentLength > maxBodyBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "body_too_large")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes) // also caps chunked bodies

	ipKey := h.opts.Hasher.Sum(ClientIP(r, h.trusted))
	// Pre-auth runs before routing so key guessing on any path is counted.
	if h.preauthPolicy != nil {
		d, err := h.opts.Preauth.Allow(r.Context(), ipKey, *h.preauthPolicy, 1)
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "limiter_unavailable")
			return
		}
		if !d.Allowed {
			headers.WriteTooMany(w, d)
			return
		}
	}

	rt := h.match(r.URL.Path)
	if rt == nil {
		writeError(w, http.StatusNotFound, "no_route")
		return
	}

	key := ipKey
	switch rt.cfg.Key {
	case "ip":
	case "api_key", "tenant":
		id, status, code := h.authenticate(r)
		if code != "" {
			writeError(w, status, code)
			return
		}
		key = id.ID
		if rt.cfg.Key == "tenant" {
			key = id.Tenant
		}
		r = r.WithContext(context.WithValue(r.Context(), identityKey{}, id))
	default: // header:<Name>
		v := r.Header.Get(rt.header)
		if v == "" {
			writeError(w, http.StatusUnauthorized, "missing_api_key")
			return
		}
		if len(v) > maxKeyLen {
			writeError(w, http.StatusBadRequest, "api_key_too_long")
			return
		}
		key = h.opts.Hasher.Sum(v)
	}

	d, err := h.lim.Allow(r.Context(), key, rt.cfg.Policy, 1)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "limiter_unavailable")
		return
	}
	if !d.Allowed {
		headers.WriteTooMany(w, d)
		return
	}
	headers.WriteLegacy(w.Header(), d)
	rt.proxy.ServeHTTP(w, r)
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
