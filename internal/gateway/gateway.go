// Package gateway is the data-plane HTTP handler: it matches a route,
// derives the rate-limit key, asks the limiter, and proxies allowed requests.
package gateway

import (
	"encoding/json"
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
	"github.com/Adarsh619/infinity-void/internal/limiter"
)

type route struct {
	cfg    config.Route
	header string // header name when keyed by header; "" means client IP
	proxy  *httputil.ReverseProxy
}

type handler struct {
	routes  []route // longest prefix first
	trusted []netip.Prefix
	lim     limiter.Limiter
}

// New builds the gateway handler for cfg using l to decide each request.
func New(cfg *config.Config, l limiter.Limiter) (http.Handler, error) {
	h := &handler{lim: l}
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
		if rc.Key == "api_key" || rc.Key == "tenant" {
			// shortcut: auth-keyed routes need Phase 2a Task 4; refuse rather than misread the key.
			return nil, fmt.Errorf("gateway: route %s: key %q is not supported yet", rc.PathPrefix, rc.Key)
		}
		header, _ := strings.CutPrefix(rc.Key, "header:")
		if rc.Key == "ip" {
			header = ""
		}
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
	}}
}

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
	rt := h.match(r.URL.Path)
	if rt == nil {
		writeError(w, http.StatusNotFound, "no_route")
		return
	}

	key := ClientIP(r, h.trusted)
	if rt.header != "" {
		key = r.Header.Get(rt.header)
		if key == "" {
			writeError(w, http.StatusUnauthorized, "missing_api_key")
			return
		}
		if len(key) > maxKeyLen {
			writeError(w, http.StatusBadRequest, "api_key_too_long")
			return
		}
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
