// Command gateway runs the Infinity Void API gateway.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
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
	"github.com/Adarsh619/infinity-void/internal/keyhash"
	"github.com/Adarsh619/infinity-void/internal/limiter"
	"github.com/Adarsh619/infinity-void/internal/limiter/local"
	"github.com/Adarsh619/infinity-void/internal/limiter/valkey"
	"github.com/Adarsh619/infinity-void/internal/obs"
)

func main() {
	cfgPath := flag.String("config", "/etc/infinity-void/gateway.yaml", "path to gateway.yaml")
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, stop, *cfgPath, log); err != nil {
		log.Error("gateway stopped", "err", err)
		os.Exit(1)
	}
}

// devPepper is the DEV-ONLY default pepper in deploy/compose/docker-compose.yml.
const devPepper = "dev-only-pepper-change-me-0123456789"

// drainTimeout bounds graceful shutdown; Compose's stop_grace_period (15s) is longer.
const drainTimeout = 10 * time.Second

// run serves until ctx ends; stop restores default signal handling so a
// second Ctrl-C / SIGTERM during the drain exits at once.
func run(ctx context.Context, stop func(), cfgPath string, log *slog.Logger) error {
	// Register SIGHUP before any slow startup work: an unhandled SIGHUP would
	// terminate the process (e.g. a reload sent right after `compose up`).
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)

	// Restart-only settings come from this first load; app re-reads the rest on reload.
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	hasher, err := keyhash.FromEnv() // always required: client IPs are hashed too
	if err != nil {
		return err
	}
	warnDevPepper(log, os.Getenv("IV_KEY_PEPPER"))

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

	client := valkey.NewClient(cfg.ValkeyAddr) // ContextTimeoutEnabled: store timeout really bounds calls
	defer func() { _ = client.Close() }()      // runs after shutdown: in-flight requests still reach Valkey

	// shortcut: the local stage reuses the route policy, so it only denies once a key
	// has spent its whole burst on this node; add a separate local policy in Phase 2.
	loc, pre := local.New(nil), local.New(nil)
	lim := &limiter.Tiered{
		Local:        loc,
		Global:       valkey.New(client, cfg.StoreTimeout),
		OnStoreError: func(error) { metrics.StoreError(context.Background()) },
	}

	deps := app.Deps{Limiter: lim, Preauth: pre, Hasher: hasher, Metrics: metrics, Log: log}
	tracing := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" // tracing is opt-in
	if tracing {
		deps.Propagator = propagation.TraceContext{} // continue the trace upstream
	}
	gw, err := app.New(cfgPath, deps)
	if err != nil {
		return err
	}
	go sweep(ctx, loc)
	go sweep(ctx, pre) // without this every client IP would stay in memory forever
	go reloadOnSIGHUP(ctx, hup, gw, log)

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
	errc := make(chan error, len(servers))
	for _, s := range servers {
		go func() { errc <- s.ListenAndServe() }()
	}
	log.Info("gateway listening", "addr", cfg.Listen, "metrics", cfg.MetricsListen, "routes", len(cfg.Routes), "valkey", cfg.ValkeyAddr)

	var serveErr error
	select {
	case serveErr = <-errc: // one listener failed: still drain the others
	case <-ctx.Done():
	}
	stop()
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

// warnDevPepper logs (without the value) when the DEV-ONLY default pepper is in use.
func warnDevPepper(log *slog.Logger, pepper string) {
	if pepper == devPepper {
		log.Warn("IV_KEY_PEPPER is the DEV-ONLY default; set a real secret (openssl rand -hex 32) outside local dev")
	}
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

// reloadOnSIGHUP re-reads gateway.yaml and keys.yaml on every SIGHUP.
// app.Reload logs and counts success, failure and restart-required fields.
func reloadOnSIGHUP(ctx context.Context, hup <-chan os.Signal, gw *app.App, log *slog.Logger) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-hup:
			log.Info("SIGHUP: reloading config")
			_, _ = gw.Reload()
		}
	}
}

// sweep drops idle local buckets every 30s until ctx ends.
func sweep(ctx context.Context, l *local.Local) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			l.Sweep()
		}
	}
}
