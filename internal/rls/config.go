// Package rls serves Envoy's rate-limit protocol (rls.proto v3) on the
// limiter engine: descriptor config, matching and the gRPC service.
package rls

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/Adarsh619/infinity-void/internal/limiter"
)

// Config is a validated ratelimitd.yaml.
type Config struct {
	GRPCListen    string
	MetricsListen string // serves /metrics and /healthz; "" = off
	ValkeyAddr    string
	StoreTimeout  time.Duration
	Domains       map[string][]*Node // top-level descriptors per domain
}

// Node is one level of a domain's descriptor tree.
type Node struct {
	Key, Value string // Value "" matches any value
	Limit      *Limit // nil = this node only holds children
	Children   []*Node
}

// Limit is what a matched descriptor is held to.
type Limit struct {
	Policy          limiter.Policy // zero if Unlimited
	Unit            string         // second, minute, hour or day
	RequestsPerUnit uint32
	Unlimited       bool // matches, but never limits
}

const (
	defaultGRPCListen   = ":8081"
	defaultStoreTimeout = 5 * time.Millisecond
	// namePrefix keeps our buckets apart from the gateway's in a shared Valkey;
	// internal/config rejects gateway policy names that start with it.
	namePrefix = "rls."
	maxNameLen = 64 // limiter.Policy.Validate's limit
)

var (
	identRe  = regexp.MustCompile(`^[A-Za-z0-9_.:/-]{1,128}$`)
	unsafeRe = regexp.MustCompile(`[^A-Za-z0-9_.-]`)
	units    = map[string]time.Duration{
		"second": time.Second, "minute": time.Minute, "hour": time.Hour, "day": 24 * time.Hour,
	}
)

type fileConfig struct {
	GRPCListen    string         `yaml:"grpc_listen"`
	MetricsListen string         `yaml:"metrics_listen"`
	ValkeyAddr    string         `yaml:"valkey_addr"`
	StoreTimeout  *time.Duration `yaml:"store_timeout"` // nil = default
	Domains       []fileDomain   `yaml:"domains"`
}

type fileDomain struct {
	Domain      string     `yaml:"domain"`
	Descriptors []fileNode `yaml:"descriptors"`
}

type fileNode struct {
	Key         string     `yaml:"key"`
	Value       *string    `yaml:"value"` // absent = any value; "" is an error, not "any"
	RateLimit   *fileLimit `yaml:"rate_limit"`
	ShadowMode  bool       `yaml:"shadow_mode"`
	Descriptors []fileNode `yaml:"descriptors"`
}

type fileLimit struct {
	Name            string `yaml:"name"`
	Unit            string `yaml:"unit"`
	RequestsPerUnit uint32 `yaml:"requests_per_unit"`
	Burst           *int64 `yaml:"burst"`     // nil = requests_per_unit
	FailOpen        *bool  `yaml:"fail_open"` // nil = true
	Unlimited       bool   `yaml:"unlimited"`
}

// Load reads path, applies defaults and validates the result.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("rls config: %w", err)
	}
	var root yaml.Node
	if err := yaml.Unmarshal(raw, &root); err != nil {
		return nil, fmt.Errorf("rls config %s: %w", path, err)
	}
	if root.Kind == 0 {
		return nil, fmt.Errorf("rls config %s: file is empty", path)
	}
	if err := rejectNulls(&root); err != nil {
		return nil, fmt.Errorf("rls config %s: %w", path, err)
	}
	var f fileConfig
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true) // unsupported envoyproxy/ratelimit fields fail loudly
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("rls config %s: %w", path, err)
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("rls config %s: only one YAML document allowed", path)
	}
	c, err := build(f)
	if err != nil {
		return nil, fmt.Errorf("rls config %s: %w", path, err)
	}
	return c, nil
}

// rejectNulls fails on any null. A blank "value:" would otherwise widen a
// descriptor to match anything, and a blank "rate_limit:" would drop its limit.
func rejectNulls(n *yaml.Node) error {
	if n.Tag == "!!null" {
		return fmt.Errorf("line %d: null value; set it or remove the key", n.Line)
	}
	for _, c := range n.Content {
		if err := rejectNulls(c); err != nil {
			return err
		}
	}
	return nil
}

func build(f fileConfig) (*Config, error) {
	c := &Config{
		GRPCListen:    f.GRPCListen,
		MetricsListen: f.MetricsListen,
		ValkeyAddr:    f.ValkeyAddr,
		StoreTimeout:  defaultStoreTimeout,
		Domains:       map[string][]*Node{},
	}
	if c.GRPCListen == "" {
		c.GRPCListen = defaultGRPCListen
	}
	if f.StoreTimeout != nil {
		c.StoreTimeout = *f.StoreTimeout
	}
	if c.StoreTimeout <= 0 {
		return nil, errors.New("store_timeout must be > 0")
	}
	if c.ValkeyAddr == "" {
		return nil, errors.New("valkey_addr is required")
	}
	if _, _, err := net.SplitHostPort(c.ValkeyAddr); err != nil || strings.ContainsAny(c.ValkeyAddr, "@/") {
		// Not quoted: it may hold a password, and errors are logged.
		return nil, errors.New("valkey_addr must be host:port (e.g. \"valkey:6379\"), with no scheme or credentials")
	}
	if _, _, err := net.SplitHostPort(c.GRPCListen); err != nil {
		return nil, fmt.Errorf("grpc_listen %q must be host:port (e.g. \":8081\")", c.GRPCListen)
	}
	if c.MetricsListen != "" {
		if _, _, err := net.SplitHostPort(c.MetricsListen); err != nil {
			return nil, fmt.Errorf("metrics_listen %q must be host:port (e.g. \":9091\")", c.MetricsListen)
		}
		if sameListener(c.GRPCListen, c.MetricsListen) {
			return nil, errors.New("metrics_listen must use a different port from grpc_listen")
		}
	}
	if len(f.Domains) == 0 {
		return nil, errors.New("domains: at least one domain is required")
	}
	names := map[string]string{} // policy name -> config path, across all domains
	for _, d := range f.Domains {
		if !identRe.MatchString(d.Domain) {
			return nil, fmt.Errorf("domain %q must match %s", d.Domain, identRe)
		}
		if _, dup := c.Domains[d.Domain]; dup {
			return nil, fmt.Errorf("duplicate domain %q", d.Domain)
		}
		if len(d.Descriptors) == 0 {
			return nil, fmt.Errorf("%s: descriptors must not be empty", d.Domain)
		}
		nodes, err := buildNodes(d.Descriptors, d.Domain, d.Domain, names)
		if err != nil {
			return nil, err
		}
		c.Domains[d.Domain] = nodes
	}
	return c, nil
}

// buildNodes converts one level of the tree. path locates it in error
// messages; name is the generated policy name so far, without namePrefix.
func buildNodes(in []fileNode, path, name string, names map[string]string) ([]*Node, error) {
	seen := map[[2]string]bool{}
	var out []*Node
	for _, f := range in {
		if !identRe.MatchString(f.Key) {
			return nil, fmt.Errorf("%s: key %q must match %s", path, f.Key, identRe)
		}
		n := &Node{Key: f.Key}
		nodePath, nodeName := path+"/"+f.Key, name+"."+f.Key
		if f.Value != nil {
			n.Value = *f.Value
			if !identRe.MatchString(n.Value) {
				return nil, fmt.Errorf("%s: value %q must match %s (no wildcards; omit value to match any)", nodePath, n.Value, identRe)
			}
			nodePath += "=" + n.Value
			nodeName += "_" + n.Value
		}
		if id := [2]string{n.Key, n.Value}; seen[id] {
			return nil, fmt.Errorf("%s: duplicate descriptor", nodePath)
		} else {
			seen[id] = true
		}
		if f.ShadowMode && (f.RateLimit == nil || f.RateLimit.Unlimited) {
			return nil, fmt.Errorf("%s: shadow_mode needs a rate_limit to observe", nodePath)
		}
		var err error
		if f.RateLimit != nil {
			if n.Limit, err = buildLimit(*f.RateLimit, f.ShadowMode, nodeName); err != nil {
				return nil, fmt.Errorf("%s: %w", nodePath, err)
			}
			if !n.Limit.Unlimited {
				pn := n.Limit.Policy.Name
				if other, dup := names[pn]; dup {
					return nil, fmt.Errorf("%s and %s both get policy name %q; set rate_limit.name on one", other, nodePath, pn)
				}
				names[pn] = nodePath
			}
		} else if len(f.Descriptors) == 0 {
			return nil, fmt.Errorf("%s: needs a rate_limit or nested descriptors", nodePath)
		}
		if n.Children, err = buildNodes(f.Descriptors, nodePath, nodeName, names); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}

func buildLimit(f fileLimit, shadow bool, generated string) (*Limit, error) {
	if f.Unlimited {
		if f != (fileLimit{Unlimited: true}) {
			return nil, errors.New("rate_limit: unlimited cannot be combined with other fields")
		}
		return &Limit{Unlimited: true}, nil
	}
	period, ok := units[f.Unit]
	if !ok {
		return nil, fmt.Errorf("rate_limit: unit %q must be second, minute, hour or day", f.Unit)
	}
	if f.RequestsPerUnit == 0 {
		return nil, errors.New("rate_limit: requests_per_unit must be >= 1")
	}
	p := limiter.Policy{
		Name: namePrefix + f.Name, Rate: int64(f.RequestsPerUnit), Period: period,
		Burst: int64(f.RequestsPerUnit), FailOpen: f.FailOpen == nil || *f.FailOpen, Shadow: shadow,
	}
	if f.Name == "" {
		p.Name = namePrefix + unsafeRe.ReplaceAllString(generated, "_")
	}
	if f.Burst != nil {
		p.Burst = *f.Burst
	}
	if len(p.Name) > maxNameLen {
		return nil, fmt.Errorf("policy name %q is longer than %d characters; set a shorter rate_limit.name", p.Name, maxNameLen)
	}
	if err := p.Validate(); err != nil {
		return nil, fmt.Errorf("rate_limit: requests_per_unit %d per %s, burst %d: %w", f.RequestsPerUnit, f.Unit, p.Burst, err)
	}
	return &Limit{Policy: p, Unit: f.Unit, RequestsPerUnit: f.RequestsPerUnit}, nil
}

// sameListener reports whether two valid host:port addresses would clash.
func sameListener(a, b string) bool {
	ha, pa, _ := net.SplitHostPort(a)
	hb, pb, _ := net.SplitHostPort(b)
	wild := func(h string) bool { return h == "" || h == "0.0.0.0" || h == "::" }
	return pa == pb && (ha == hb || wild(ha) || wild(hb))
}
