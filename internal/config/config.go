// Package config loads and validates the gateway's YAML configuration.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/Adarsh619/infinity-void/internal/limiter"
)

// Config is the validated gateway configuration.
type Config struct {
	Listen         string
	ValkeyAddr     string
	StoreTimeout   time.Duration
	TrustedProxies []string // CIDRs whose X-Forwarded-For is trusted
	KeysFile       string   // hashed API keys; required by api_key/tenant routes
	// Preauth, if set, is a local-only per-IP limit applied before routing
	// and authentication (FailOpen is irrelevant: it never touches the store).
	Preauth   *limiter.Policy
	AccessLog bool // one JSON line per request (default true)
	// RateLimitHeaders is "legacy" (default), "ietf", "both" or "none".
	RateLimitHeaders string
	// MetricsListen serves /metrics and /healthz on a separate listener; "" = off.
	MetricsListen string
	Routes        []Route
}

// Route maps a path prefix to an upstream and the limit applied to it.
type Route struct {
	PathPrefix string
	Upstream   string
	Key        string // "ip", "api_key", "tenant" or "header:<Name>"
	Policy     limiter.Policy
}

const (
	// reservedPrefix keeps gateway buckets apart from ratelimitd's in a shared Valkey.
	reservedPrefix      = "rls."
	defaultListen       = ":8080"
	defaultStoreTimeout = 5 * time.Millisecond
)

// File shapes: kept separate so YAML concerns (optional fields, defaults)
// stay out of the limiter package.
type fileConfig struct {
	Listen           string         `yaml:"listen"`
	ValkeyAddr       string         `yaml:"valkey_addr"`
	StoreTimeout     *time.Duration `yaml:"store_timeout"` // nil = default
	TrustedProxies   []string       `yaml:"trusted_proxies"`
	AccessLog        *bool          `yaml:"access_log"` // nil = default true
	MetricsListen    string         `yaml:"metrics_listen"`
	RateLimitHeaders string         `yaml:"rate_limit_headers"`
	KeysFile         string         `yaml:"api_keys_file"`
	Preauth          *filePolicy    `yaml:"preauth"`
	Routes           []fileRoute    `yaml:"routes"`
}

type fileRoute struct {
	PathPrefix string     `yaml:"path_prefix"`
	Upstream   string     `yaml:"upstream"`
	Key        string     `yaml:"key"`
	Policy     filePolicy `yaml:"policy"`
}

type filePolicy struct {
	Name     string        `yaml:"name"`
	Rate     int64         `yaml:"rate"`
	Period   time.Duration `yaml:"period"`
	Burst    int64         `yaml:"burst"`
	FailOpen *bool         `yaml:"fail_open"` // nil = default true
	Shadow   bool          `yaml:"shadow"`    // observe only: count denials, never enforce
}

// Load reads and parses the file at path. A relative api_keys_file is looked
// up next to it.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	c, err := Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	// "/..." isn't absolute for filepath on Windows, but it is meant to be.
	if k := c.KeysFile; k != "" && !filepath.IsAbs(k) && !strings.HasPrefix(k, "/") {
		c.KeysFile = filepath.Join(filepath.Dir(path), k)
	}
	return c, nil
}

// Parse decodes a gateway.yaml document, applies defaults and validates it.
func Parse(raw []byte) (*Config, error) {
	var f fileConfig
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true) // a typo'd key is an error, not a silently ignored setting
	if err := dec.Decode(&f); errors.Is(err, io.EOF) {
		return nil, errors.New("file is empty")
	} else if err != nil {
		return nil, err
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil, errors.New("only one YAML document allowed")
	}

	c := &Config{
		Listen:           f.Listen,
		ValkeyAddr:       f.ValkeyAddr,
		StoreTimeout:     defaultStoreTimeout,
		TrustedProxies:   f.TrustedProxies,
		KeysFile:         f.KeysFile,
		AccessLog:        f.AccessLog == nil || *f.AccessLog,
		MetricsListen:    f.MetricsListen,
		RateLimitHeaders: f.RateLimitHeaders,
	}
	if c.RateLimitHeaders == "" {
		c.RateLimitHeaders = "legacy"
	}
	if f.Preauth != nil {
		c.Preauth = &limiter.Policy{
			Name: f.Preauth.Name, Rate: f.Preauth.Rate, Period: f.Preauth.Period, Burst: f.Preauth.Burst,
			Shadow: f.Preauth.Shadow,
		}
	}
	if c.Listen == "" {
		c.Listen = defaultListen
	}
	if f.StoreTimeout != nil {
		if *f.StoreTimeout <= 0 {
			return nil, errors.New("store_timeout must be > 0")
		}
		c.StoreTimeout = *f.StoreTimeout
	}
	for _, r := range f.Routes {
		failOpen := true
		if r.Policy.FailOpen != nil {
			failOpen = *r.Policy.FailOpen
		}
		c.Routes = append(c.Routes, Route{
			PathPrefix: trimSlash(r.PathPrefix),
			Upstream:   r.Upstream,
			Key:        r.Key,
			Policy: limiter.Policy{
				Name: r.Policy.Name, Rate: r.Policy.Rate, Period: r.Policy.Period,
				Burst: r.Policy.Burst, FailOpen: failOpen, Shadow: r.Policy.Shadow,
			},
		})
	}
	if err := c.validate(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Config) validate() error {
	if c.ValkeyAddr == "" {
		return errors.New("valkey_addr is required")
	}
	if _, _, err := net.SplitHostPort(c.ValkeyAddr); err != nil || strings.ContainsAny(c.ValkeyAddr, "@/") {
		// Not quoted: it may hold a password, and errors are logged.
		return errors.New("valkey_addr must be host:port (e.g. \"valkey:6379\"), with no scheme or credentials")
	}
	switch c.RateLimitHeaders {
	case "legacy", "ietf", "both", "none":
	default:
		return fmt.Errorf("rate_limit_headers %q must be legacy, ietf, both or none", c.RateLimitHeaders)
	}
	if _, _, err := net.SplitHostPort(c.Listen); err != nil {
		return fmt.Errorf("listen %q must be host:port (e.g. \":8080\")", c.Listen)
	}
	if c.MetricsListen != "" {
		if _, _, err := net.SplitHostPort(c.MetricsListen); err != nil {
			return fmt.Errorf("metrics_listen %q must be host:port (e.g. \":9090\")", c.MetricsListen)
		}
		if sameListener(c.Listen, c.MetricsListen) {
			return errors.New("metrics_listen must use a different port from listen (metrics never go on the public port)")
		}
	}
	for _, cidr := range c.TrustedProxies {
		if _, err := netip.ParsePrefix(cidr); err != nil {
			return fmt.Errorf("trusted_proxies: %q is not a CIDR (e.g. 10.0.0.0/8)", cidr)
		}
	}
	if len(c.Routes) == 0 {
		return errors.New("at least one route is required")
	}
	seen := map[string]bool{}
	names := map[string]bool{} // policy name = bucket namespace; sharing it would share buckets
	if c.Preauth != nil {
		if err := c.Preauth.Validate(); err != nil {
			return fmt.Errorf("preauth: %w", err)
		}
		if strings.HasPrefix(c.Preauth.Name, reservedPrefix) {
			return fmt.Errorf("preauth: policy name %q: the %q prefix is reserved for ratelimitd", c.Preauth.Name, reservedPrefix)
		}
		names[c.Preauth.Name] = true
	}
	for i, r := range c.Routes {
		if strings.HasPrefix(r.Policy.Name, reservedPrefix) {
			return fmt.Errorf("routes[%d]: policy name %q: the %q prefix is reserved for ratelimitd", i, r.Policy.Name, reservedPrefix)
		}
		if names[r.Policy.Name] {
			return fmt.Errorf("routes[%d]: duplicate policy name %q", i, r.Policy.Name)
		}
		names[r.Policy.Name] = true
		if !strings.HasPrefix(r.PathPrefix, "/") || path.Clean(r.PathPrefix) != r.PathPrefix {
			return fmt.Errorf("routes[%d]: path_prefix %q must start with / and have no empty, . or .. segments", i, r.PathPrefix)
		}
		if seen[r.PathPrefix] {
			return fmt.Errorf("routes[%d]: duplicate path_prefix %q", i, r.PathPrefix)
		}
		seen[r.PathPrefix] = true

		u, err := url.Parse(r.Upstream)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
			u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			// Not quoted: it may hold a password, and errors are logged.
			return fmt.Errorf("routes[%d] (%s): upstream must be an http(s) URL with a host and no credentials, query or fragment", i, r.PathPrefix)
		}
		switch name, isHeader := strings.CutPrefix(r.Key, "header:"); {
		case r.Key == "ip", isHeader && isToken(name):
		case r.Key == "api_key", r.Key == "tenant":
			if c.KeysFile == "" {
				return fmt.Errorf("routes[%d]: key %q requires api_keys_file", i, r.Key)
			}
		default:
			return fmt.Errorf(`routes[%d]: key %q must be "ip", "api_key", "tenant" or "header:<Name>"`, i, r.Key)
		}
		if err := r.Policy.Validate(); err != nil {
			return fmt.Errorf("routes[%d]: %w", i, err)
		}
	}
	return nil
}

// trimSlash drops one trailing slash ("/api/" -> "/api") but keeps "/".
func trimSlash(p string) string {
	if len(p) > 1 {
		return strings.TrimSuffix(p, "/")
	}
	return p
}

// sameListener reports whether two host:port addresses could bind the same
// socket: same port, and the same host or either one a wildcard.
func sameListener(a, b string) bool {
	ha, pa, _ := net.SplitHostPort(a)
	hb, pb, _ := net.SplitHostPort(b)
	wild := func(h string) bool { return h == "" || h == "0.0.0.0" || h == "::" }
	return pa == pb && (ha == hb || wild(ha) || wild(hb))
}

// isToken reports whether s is a valid HTTP header field name (RFC 9110 token).
func isToken(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', strings.ContainsRune("!#$%&'*+-.^_`|~", c):
		default:
			return false
		}
	}
	return true
}
