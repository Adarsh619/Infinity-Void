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
	mu   sync.Mutex // serialises Reload
	path string
	deps Deps
	h    atomic.Pointer[http.Handler]
	cur  atomic.Pointer[config.Config]
}

// New loads cfgPath (and its key file) and builds the first handler.
func New(cfgPath string, d Deps) (*App, error) {
	a := &App{path: cfgPath, deps: d}
	cfg, h, err := a.build()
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
	a.mu.Lock()
	defer a.mu.Unlock()
	ctx := context.Background()

	cfg, h, err := a.build()
	if err != nil {
		a.deps.Metrics.Reload(ctx, false)
		a.logf(slog.LevelError, "config reload failed; keeping the previous config", "err", err)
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

func (a *App) build() (*config.Config, http.Handler, error) {
	cfg, err := config.Load(a.path)
	if err != nil {
		return nil, nil, err
	}
	opts := gateway.Options{Hasher: a.deps.Hasher, Preauth: a.deps.Preauth, Metrics: a.deps.Metrics, Propagator: a.deps.Propagator}
	if cfg.APIKeysFile != "" {
		if opts.Keys, err = keystore.Load(cfg.APIKeysFile); err != nil {
			return nil, nil, err
		}
	}
	if cfg.AccessLog {
		opts.AccessLog = a.deps.Log
	}
	h, err := gateway.New(cfg, a.deps.Limiter, opts)
	if err != nil {
		return nil, nil, err
	}
	return cfg, h, nil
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
