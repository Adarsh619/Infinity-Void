// Package app builds the gateway handler from its config files and swaps it
// atomically on Reload, so routes, policies and API keys change without a
// restart. Limiter state lives in Deps and survives every reload.
package app

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"

	"go.opentelemetry.io/otel/propagation"

	"github.com/Adarsh619/infinity-void/internal/config"
	"github.com/Adarsh619/infinity-void/internal/gateway"
	"github.com/Adarsh619/infinity-void/internal/keyhash"
	"github.com/Adarsh619/infinity-void/internal/keystore"
	"github.com/Adarsh619/infinity-void/internal/limiter"
	"github.com/Adarsh619/infinity-void/internal/obs"
)

// Deps are the long-lived parts shared by every handler the App builds.
type Deps struct {
	Limiter limiter.Limiter // shared across reloads: keeps bucket state
	Preauth limiter.Limiter // shared across reloads; used only if config has preauth
	Hasher  *keyhash.Hasher
	Metrics *obs.Metrics
	Log     *slog.Logger // reload messages; also the access log when cfg.AccessLog
	// Propagator injects trace context upstream; nil when tracing is off.
	Propagator propagation.TextMapPropagator
}

// App serves the current gateway handler and replaces it on Reload.
type App struct {
	mu   sync.Mutex // serialises Reload and Apply
	path string     // for Reload
	deps Deps
	h    atomic.Pointer[http.Handler]
	cur  atomic.Pointer[config.Config]
}

// New loads cfgPath (and its key file) and builds the first handler.
func New(cfgPath string, d Deps) (*App, error) {
	cfg, keys, err := load(cfgPath)
	if err != nil {
		return nil, err
	}
	a, err := NewWith(cfg, keys, d)
	if err != nil {
		return nil, err
	}
	a.path = cfgPath
	return a, nil
}

// NewWith is New for a config that is already loaded; it changes through
// Apply, not Reload. keys may be nil if no route needs them.
func NewWith(cfg *config.Config, keys *keystore.Store, d Deps) (*App, error) {
	a := &App{deps: d}
	h, err := a.build(cfg, keys)
	if err != nil {
		return nil, err
	}
	a.h.Store(&h)
	a.cur.Store(cfg)
	return a, nil
}

// ServeHTTP serves with whichever handler is current.
func (a *App) ServeHTTP(w http.ResponseWriter, r *http.Request) { (*a.h.Load()).ServeHTTP(w, r) }

// Config returns the running config (restart-required fields keep their
// startup values until the process restarts).
func (a *App) Config() *config.Config { return a.cur.Load() }

// Reload rebuilds from disk. It is all-or-nothing: on any error the old
// handler keeps serving. restartRequired lists changed fields that only
// take effect after a restart; everything else is applied.
func (a *App) Reload() (restartRequired []string, err error) {
	a.mu.Lock() // from the first read, so that the last Reload to start wins
	defer a.mu.Unlock()
	cfg, keys, err := load(a.path)
	if err != nil {
		a.deps.Metrics.Reload(context.Background(), false)
	} else {
		restartRequired, err = a.apply(cfg, keys)
	}
	if err != nil {
		a.logf(slog.LevelError, "config reload failed; keeping the previous config", "err", err)
	}
	return restartRequired, err
}

// Apply is Reload for a config that is already loaded. The caller logs the error.
func (a *App) Apply(cfg *config.Config, keys *keystore.Store) (restartRequired []string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.apply(cfg, keys)
}

func (a *App) apply(cfg *config.Config, keys *keystore.Store) (restartRequired []string, err error) {
	ctx := context.Background()
	h, err := a.build(cfg, keys)
	if err != nil {
		a.deps.Metrics.Reload(ctx, false)
		return nil, err
	}
	old := a.cur.Load()
	restartRequired = restartFields(old, cfg)
	// The process keeps its startup values for these until restarted.
	cfg.Listen, cfg.ValkeyAddr, cfg.StoreTimeout, cfg.MetricsListen = old.Listen, old.ValkeyAddr, old.StoreTimeout, old.MetricsListen

	a.h.Store(&h)
	a.cur.Store(cfg)
	a.deps.Metrics.Reload(ctx, true)
	a.logf(slog.LevelInfo, "config reloaded", "routes", len(cfg.Routes))
	if len(restartRequired) > 0 {
		a.logf(slog.LevelWarn, fmt.Sprintf("restart required for: %v", restartRequired))
	}
	return restartRequired, nil
}

// load reads the config at path and the key file it names; without one, the
// key store is nil.
func load(path string) (*config.Config, *keystore.Store, error) {
	cfg, err := config.Load(path)
	if err != nil || cfg.KeysFile == "" {
		return cfg, nil, err
	}
	keys, err := keystore.Load(cfg.KeysFile)
	return cfg, keys, err
}

func (a *App) build(cfg *config.Config, keys *keystore.Store) (http.Handler, error) {
	opts := gateway.Options{Keys: keys, Hasher: a.deps.Hasher, Preauth: a.deps.Preauth, Metrics: a.deps.Metrics, Propagator: a.deps.Propagator}
	if cfg.AccessLog {
		opts.AccessLog = a.deps.Log
	}
	return gateway.New(cfg, a.deps.Limiter, opts)
}

// restartFields lists fields the running process cannot change in place.
func restartFields(old, cur *config.Config) []string {
	var f []string
	if old.Listen != cur.Listen {
		f = append(f, "listen")
	}
	if old.ValkeyAddr != cur.ValkeyAddr {
		f = append(f, "valkey_addr")
	}
	if old.StoreTimeout != cur.StoreTimeout {
		f = append(f, "store_timeout")
	}
	if old.MetricsListen != cur.MetricsListen {
		f = append(f, "metrics_listen")
	}
	return f
}

func (a *App) logf(level slog.Level, msg string, args ...any) {
	if a.deps.Log != nil {
		a.deps.Log.Log(context.Background(), level, msg, args...)
	}
}
