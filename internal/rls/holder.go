package rls

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"

	"github.com/Adarsh619/infinity-void/internal/obs"
)

// Holder serves the current config and replaces it on Reload. Limiter state
// lives elsewhere, so buckets survive a reload.
type Holder struct {
	mu   sync.Mutex // serialises Reload and Apply
	path string     // for Reload
	m    *obs.Metrics
	log  *slog.Logger
	cur  atomic.Pointer[Config]
}

// NewHolder loads path. m may be nil.
func NewHolder(path string, m *obs.Metrics, log *slog.Logger) (*Holder, error) {
	c, err := Load(path)
	if err != nil {
		return nil, err
	}
	h := NewHolderWith(c, m, log)
	h.path = path
	return h, nil
}

// NewHolderWith is NewHolder for a config that is already loaded; it changes
// through Apply, not Reload.
func NewHolderWith(c *Config, m *obs.Metrics, log *slog.Logger) *Holder {
	h := &Holder{m: m, log: log}
	h.cur.Store(c)
	return h
}

// Current returns the running config. Callers must not modify it.
func (h *Holder) Current() *Config { return h.cur.Load() }

// Reload re-reads the file. On any error the old config stays. restartRequired
// lists changed fields that keep their running value until a restart.
func (h *Holder) Reload() (restartRequired []string, err error) {
	h.mu.Lock() // from the read on, so that the last Reload to start wins
	defer h.mu.Unlock()
	c, err := Load(h.path)
	if err != nil {
		h.m.Reload(context.Background(), false)
		h.log.Error("config reload failed; keeping the previous config", "err", err)
		return nil, err
	}
	return h.apply(c), nil
}

// Apply is Reload for a config that is already loaded. h owns c from then on.
func (h *Holder) Apply(c *Config) (restartRequired []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.apply(c)
}

func (h *Holder) apply(c *Config) (restartRequired []string) {
	old := h.cur.Load()
	for _, f := range []struct {
		name    string
		changed bool
	}{
		{"grpc_listen", c.GRPCListen != old.GRPCListen},
		{"metrics_listen", c.MetricsListen != old.MetricsListen},
		{"valkey_addr", c.ValkeyAddr != old.ValkeyAddr},
		{"store_timeout", c.StoreTimeout != old.StoreTimeout},
	} {
		if f.changed {
			restartRequired = append(restartRequired, f.name)
		}
	}
	c.GRPCListen, c.MetricsListen, c.ValkeyAddr, c.StoreTimeout = old.GRPCListen, old.MetricsListen, old.ValkeyAddr, old.StoreTimeout

	h.cur.Store(c)
	h.m.Reload(context.Background(), true)
	h.log.Info("config reloaded", "domains", len(c.Domains))
	if len(restartRequired) > 0 {
		h.log.Warn("restart required for changed fields", "fields", restartRequired)
	}
	return restartRequired
}
