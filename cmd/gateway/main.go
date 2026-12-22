// Command gateway runs the Infinity Void API gateway.
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	promexp "go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/Adarsh619/infinity-void/internal/app"
	"github.com/Adarsh619/infinity-void/internal/config"
	"github.com/Adarsh619/infinity-void/internal/health"
	"github.com/Adarsh619/infinity-void/internal/keyhash"
	"github.com/Adarsh619/infinity-void/internal/keystore"
	"github.com/Adarsh619/infinity-void/internal/limiter"
	"github.com/Adarsh619/infinity-void/internal/limiter/local"
	"github.com/Adarsh619/infinity-void/internal/limiter/valkey"
	"github.com/Adarsh619/infinity-void/internal/node"
	"github.com/Adarsh619/infinity-void/internal/obs"
)

const defaultConfig = "/etc/infinity-void/gateway.yaml"

// options say where the config comes from: a file or the control plane.
type options struct {
	config  string // "" = defaultConfig, unless control.URL is set
	control node.Options
	health  string // address of the health listener; "" = off
}

func main() {
	cfgPath := flag.String("config", "", "path to gateway.yaml (default "+defaultConfig+")")
	control := node.AddFlags(flag.CommandLine)
	healthListen := flag.String("health-listen", "", "address for /healthz and /readyz, open before the first config arrives (empty = off)")
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	if flag.NArg() > 0 { // flag stops at the first one and would ignore the flags after it
		err = errors.New("unexpected argument; write boolean flags as -flag or -flag=false")
	} else {
		err = run(ctx, stop, options{config: *cfgPath, control: *control, health: *healthListen}, log)
	}
	if err != nil {
		log.Error("gateway stopped", "err", err)
		os.Exit(1)
	}
}

// drainTimeout bounds graceful shutdown; Compose's stop_grace_period (15s) is longer.
const drainTimeout = 10 * time.Second

// run serves until ctx ends; stop restores default signal handling so a
// second Ctrl-C / SIGTERM during the drain exits at once.
func run(ctx context.Context, stop func(), o options, log *slog.Logger) error {
	// Register SIGHUP before any slow startup work: an unhandled SIGHUP would
	// terminate the process (e.g. a reload sent right after `compose up`).
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)

	// Open before anything slow, and closed last.
	hc, err := health.Start(o.health)
	if err != nil {
		return err
	}
	defer func() { _ = hc.Close() }()

	hasher, err := keyhash.FromEnv() // always required: client IPs are hashed too
	if err != nil {
		return err
	}
	keyhash.WarnDevPepper(log, os.Getenv(keyhash.EnvVar))
	valkeyAuth, err := valkey.AuthFromEnv()
	if err != nil {
		return err
	}

	exporter, err := promexp.New()
	if err != nil {
		return err
	}
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(exporter))
	defer func() { _ = mp.Shutdown(context.Background()) }()
	metrics, err := obs.NewMetrics(mp)
	if err != nil {
		return err
	}

	// Restart-only settings come from this first config; the app applies the rest on every change.
	var (
		cfg    *config.Config
		keys   *keystore.Store // control mode only
		syncer *node.Syncer    // nil = run from files
	)
	if o.control.URL == "" {
		o.config = cmp.Or(o.config, defaultConfig)
		if cfg, err = config.Load(o.config); err != nil {
			return err
		}
	} else {
		if o.config != "" {
			return errors.New("-config and -control-url exclude each other")
		}
		if syncer, err = node.New(o.control, "gateway", hasher, metrics, log); err != nil {
			return err
		}
		go onSIGHUP(ctx, hup, func() { log.Info("SIGHUP: nothing to reload, config comes from the control plane") })
		if err := syncer.Start(ctx, func(s node.Snapshot) (err error) {
			if cfg, keys, err = fromSnapshot(s); err == nil {
				// A safeguard: if the gateway can't be built from it, the cache may still work.
				_, err = app.NewWith(cfg, keys, app.Deps{Preauth: local.New(nil), Hasher: hasher})
			}
			return err
		}); err != nil {
			log.Info("stopped before a config arrived")
			return nil
		}
	}

	valkeyLog := log.With("valkey", cfg.ValkeyAddr)
	client := valkey.NewClient(cfg.ValkeyAddr, valkeyAuth, limiter.LogErrors(valkeyLog, "cannot connect to valkey", 30*time.Second))
	defer func() { _ = client.Close() }() // runs after shutdown: in-flight requests still reach Valkey

	// shortcut: the local stage reuses the route policy, so it only denies once a key
	// has spent its whole burst on this node; add a separate local policy in Phase 2.
	loc, pre := local.New(nil), local.New(nil)
	logStoreError := limiter.LogErrors(valkeyLog, "valkey check failed: each policy's fail_open decides", 30*time.Second)
	lim := &limiter.Tiered{
		Local:  loc,
		Global: valkey.New(client, cfg.StoreTimeout),
		OnStoreError: func(err error) {
			metrics.StoreError(context.Background())
			logStoreError(err)
		},
	}

	deps := app.Deps{Limiter: lim, Preauth: pre, Hasher: hasher, Metrics: metrics, Log: log}
	tracing := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" // tracing is opt-in
	if tracing {
		deps.Propagator = propagation.TraceContext{} // continue the trace upstream
	}
	var gw *app.App
	if syncer == nil {
		gw, err = app.New(o.config, deps)
	} else {
		gw, err = app.NewWith(cfg, keys, deps)
	}
	if err != nil {
		return err
	}
	go loc.SweepEvery(ctx, 30*time.Second)
	go pre.SweepEvery(ctx, 30*time.Second) // without this every client IP would stay in memory forever
	if syncer == nil {
		go onSIGHUP(ctx, hup, func() {
			log.Info("SIGHUP: reloading config")
			_, _ = gw.Reload() // logs and counts the result itself
		})
	}

	var handler http.Handler = gw
	if tracing {
		exp, err := otlptracehttp.New(ctx)
		if err != nil {
			return err
		}
		tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exp))
		defer func() { _ = tp.Shutdown(context.Background()) }() // flushes pending spans
		handler = obs.TraceHandler(tp, deps.Propagator, gw)      // method + path only, like the access log
		log.Info("tracing enabled", "exporter", "otlp/http")
	}

	servers := []*http.Server{newServer(cfg.Listen, handler)}
	if cfg.MetricsListen != "" {
		mux := http.NewServeMux()
		mux.Handle("/metrics", promhttp.Handler())
		mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
		servers = append(servers, newServer(cfg.MetricsListen, mux))
	}
	var listeners []net.Listener // all bound before the first serves, so that "ready" is true
	for i, s := range servers {
		ln, err := net.Listen("tcp", s.Addr)
		if err != nil {
			for _, l := range listeners {
				_ = l.Close()
			}
			return fmt.Errorf("%s: %w", []string{"listen", "metrics_listen"}[i], err)
		}
		listeners = append(listeners, ln)
	}
	errc := make(chan error, len(servers))
	for i, s := range servers {
		go func() { errc <- s.Serve(listeners[i]) }()
	}
	hc.Ready()
	log.Info("gateway listening", "addr", cfg.Listen, "metrics", cfg.MetricsListen, "routes", len(cfg.Routes), "valkey", cfg.ValkeyAddr)

	if syncer != nil {
		syncCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			syncer.Run(syncCtx, func(s node.Snapshot) ([]string, error) {
				cfg, keys, err := fromSnapshot(s)
				if err != nil {
					metrics.Reload(syncCtx, false) // Apply counts the rest
					return nil, err
				}
				return gw.Apply(cfg, keys)
			})
		}()
		defer func() { cancel(); <-done }() // it may be writing its cache
	}

	var serveErr error
	select {
	case serveErr = <-errc: // one listener failed: still drain the others
	case <-ctx.Done():
	}
	stop()
	hc.NotReady("shutting down")
	log.Info("shutting down", "drain", drainTimeout.String())
	return errors.Join(serveErr, shutdown(servers, drainTimeout, log))
}

// shutdown drains every server in parallel within timeout. A drain that runs
// out of time closes the remaining connections, is logged, and is not an error.
func shutdown(servers []*http.Server, timeout time.Duration, log *slog.Logger) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	errs := make([]error, len(servers))
	var wg sync.WaitGroup
	for i, s := range servers {
		wg.Go(func() {
			err := s.Shutdown(ctx)
			if errors.Is(err, context.DeadlineExceeded) {
				log.Warn("drain timeout: closing remaining connections", "addr", s.Addr, "after", timeout.String())
				err = s.Close()
			}
			errs[i] = err
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

func newServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
}

// onSIGHUP calls f on every SIGHUP until ctx ends.
func onSIGHUP(ctx context.Context, hup <-chan os.Signal, f func()) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-hup:
			f()
		}
	}
}

// fromSnapshot is what loading gateway.yaml and keys.yaml is in file mode.
func fromSnapshot(s node.Snapshot) (*config.Config, *keystore.Store, error) {
	cfg, err := config.Parse([]byte(s.Config))
	if err != nil {
		return nil, nil, err
	}
	byHash := make(map[string]keystore.Key, len(s.Keys))
	for _, k := range s.Keys {
		byHash[k.Hash] = keystore.Key{ID: k.ID, Tenant: k.Tenant}
	}
	keys, err := keystore.FromHashes(byHash)
	return cfg, keys, err
}
