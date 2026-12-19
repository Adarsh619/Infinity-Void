// Package config loads and validates the gateway's YAML configuration.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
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
	APIKeysFile    string   // hashed API keys; required by api_key/tenant routes
	// Preauth, if set, is a local-only per-IP limit applied before routing
	// and authentication (FailOpen is irrelevant: it never touches the store).
	Preauth   *limiter.Policy
	AccessLog bool // one JSON line per request (default true)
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
	defaultListen       = ":8080"
	defaultStoreTimeout = 5 * time.Millisecond
)

// File shapes: kept separate so YAML concerns (optional fields, defaults)
// stay out of the limiter package.
type fileConfig struct {
	Listen         string        `yaml:"listen"`
	ValkeyAddr     string        `yaml:"valkey_addr"`
	StoreTimeout   time.Duration `yaml:"store_timeout"`
	TrustedProxies []string      `yaml:"trusted_proxies"`
	AccessLog      *bool         `yaml:"access_log"` // nil = default true
	MetricsListen  string        `yaml:"metrics_listen"`
	APIKeysFile    string        `yaml:"api_keys_file"`
	Preauth        *filePolicy   `yaml:"preauth"`
	Routes         []fileRoute   `yaml:"routes"`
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
}

// Load reads path, applies defaults and validates the result.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	var f fileConfig
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true) // a typo'd key is an error, not a silently ignored setting
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}

	c := &Config{
		Listen:         f.Listen,
		ValkeyAddr:     f.ValkeyAddr,
		StoreTimeout:   f.StoreTimeout,
		TrustedProxies: f.TrustedProxies,
		APIKeysFile:    f.APIKeysFile,
		AccessLog:      f.AccessLog == nil || *f.AccessLog,
		MetricsListen:  f.MetricsListen,
	}
	if f.Preauth != nil {
		c.Preauth = &limiter.Policy{
			Name: f.Preauth.Name, Rate: f.Preauth.Rate, Period: f.Preauth.Period, Burst: f.Preauth.Burst,
		}
	}
	if c.Listen == "" {
		c.Listen = defaultListen
	}
	if c.StoreTimeout == 0 {
		c.StoreTimeout = defaultStoreTimeout
	}
	for _, r := range f.Routes {
		failOpen := true
		if r.Policy.FailOpen != nil {
			failOpen = *r.Policy.FailOpen
		}
		c.Routes = append(c.Routes, Route{
			PathPrefix: r.PathPrefix,
			Upstream:   r.Upstream,
			Key:        r.Key,
			Policy: limiter.Policy{
				Name: r.Policy.Name, Rate: r.Policy.Rate, Period: r.Policy.Period,
				Burst: r.Policy.Burst, FailOpen: failOpen,
			},
		})
	}
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	return c, nil
}

func (c *Config) validate() error {
	if c.ValkeyAddr == "" {
		return errors.New("valkey_addr is required")
	}
	if c.MetricsListen != "" && c.MetricsListen == c.Listen {
		return errors.New("metrics_listen must differ from listen (metrics never go on the public port)")
	}
	if c.StoreTimeout < 0 {
		return errors.New("store_timeout must be > 0")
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
		names[c.Preauth.Name] = true
	}
	for i, r := range c.Routes {
		if names[r.Policy.Name] {
			return fmt.Errorf("routes[%d]: duplicate policy name %q", i, r.Policy.Name)
		}
		names[r.Policy.Name] = true
		if !strings.HasPrefix(r.PathPrefix, "/") {
			return fmt.Errorf("routes[%d]: path_prefix %q must start with /", i, r.PathPrefix)
		}
		if seen[r.PathPrefix] {
			return fmt.Errorf("routes[%d]: duplicate path_prefix %q", i, r.PathPrefix)
		}
		seen[r.PathPrefix] = true

		u, err := url.Parse(r.Upstream)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("routes[%d]: upstream %q must be an http(s) URL with a host", i, r.Upstream)
		}
		switch name, isHeader := strings.CutPrefix(r.Key, "header:"); {
		case r.Key == "ip", isHeader && name != "":
		case r.Key == "api_key", r.Key == "tenant":
			if c.APIKeysFile == "" {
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
