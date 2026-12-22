// Command ratelimitd serves Envoy's rate-limit protocol (rls.proto v3) on the
// Infinity Void limiter engine.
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
	"syscall"
	"time"

	rlsv3 "github.com/envoyproxy/go-control-plane/envoy/service/ratelimit/v3"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	promexp "go.opentelemetry.io/otel/exporters/prometheus"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"google.golang.org/grpc"
	grpchealth "google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/keepalive"

	"github.com/Adarsh619/infinity-void/internal/health"
	"github.com/Adarsh619/infinity-void/internal/keyhash"
	"github.com/Adarsh619/infinity-void/internal/limiter"
	"github.com/Adarsh619/infinity-void/internal/limiter/local"
	"github.com/Adarsh619/infinity-void/internal/limiter/valkey"
	"github.com/Adarsh619/infinity-void/internal/node"
	"github.com/Adarsh619/infinity-void/internal/obs"
	"github.com/Adarsh619/infinity-void/internal/rls"
)

// drainTimeout bounds graceful shutdown; Compose's stop_grace_period (15s) is longer.
const drainTimeout = 10 * time.Second

const defaultConfig = "/etc/infinity-void/ratelimitd.yaml"

// options say where the config comes from: a file or the control plane.
type options struct {
	config  string // "" = defaultConfig, unless control.URL is set
	control node.Options
	health  string // address of the health listener; "" = off
}

func main() {
	cfgPath := flag.String("config", "", "path to ratelimitd.yaml (default "+defaultConfig+")")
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
		log.Error("ratelimitd stopped", "err", err)
		os.Exit(1)
	}
}

// run serves until ctx ends; stop restores default signal handling so a
// second Ctrl-C / SIGTERM during the drain exits at once.
func run(ctx context.Context, stop func(), o options, log *slog.Logger) error {
	// Before any slow startup work: an unhandled SIGHUP would end the process.
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)

	// Open before anything slow, and closed last.
	hc, err := health.Start(o.health)
	if err != nil {
		return err
	}
	defer func() { _ = hc.Close() }()

	hasher, err := keyhash.FromEnv()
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

	var (
		holder *rls.Holder
		syncer *node.Syncer // nil = run from a file
	)
	if o.control.URL == "" {
		if holder, err = rls.NewHolder(cmp.Or(o.config, defaultConfig), metrics, log); err != nil {
			return err
		}
	} else {
		if o.config != "" {
			return errors.New("-config and -control-url exclude each other")
		}
		if syncer, err = node.New(o.control, "ratelimitd", hasher, metrics, log); err != nil {
			return err
		}
		go onSIGHUP(ctx, hup, func() { log.Info("SIGHUP: nothing to reload, config comes from the control plane") })
		if err := syncer.Start(ctx, func(s node.Snapshot) error {
			c, err := rls.Parse([]byte(s.Config))
			if err == nil {
				holder = rls.NewHolderWith(c, metrics, log)
			}
			return err
		}); err != nil {
			log.Info("stopped before a config arrived")
			return nil
		}
	}
	cfg := holder.Current() // for the restart-only settings

	valkeyLog := log.With("valkey", cfg.ValkeyAddr)
	client := valkey.NewClient(cfg.ValkeyAddr, valkeyAuth, limiter.LogErrors(valkeyLog, "cannot connect to valkey", 30*time.Second))
	defer func() { _ = client.Close() }() // runs after the drain: in-flight calls still reach Valkey

	// shortcut: the local stage reuses the descriptor policy, so it only denies once a
	// key has spent its whole burst on this node; add a separate local policy in Phase 6.
	loc := local.New(nil)
	logStoreError := limiter.LogErrors(valkeyLog, "valkey check failed: each policy's fail_open decides", 30*time.Second)
	lim := &limiter.Tiered{
		Local:  loc,
		Global: valkey.New(client, cfg.StoreTimeout),
		OnStoreError: func(err error) {
			metrics.StoreError(context.Background())
			logStoreError(err)
		},
	}

	srv := grpc.NewServer(append(rls.ServerOptions(),
		// Stop waits for unfinished handshakes, 120s by default: a silent
		// connection would hold shutdown past Compose's 15s kill.
		grpc.ConnectionTimeout(3*time.Second),
		// The default disconnects clients that ping more than every 5 minutes, as Envoy may.
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 10 * time.Second, PermitWithoutStream: true}),
	)...)
	rlsv3.RegisterRateLimitServiceServer(srv, rls.NewService(holder.Current, lim, hasher, metrics))
	hs := grpchealth.NewServer() // liveness only: SERVING until shutdown, whatever Valkey's state
	healthpb.RegisterHealthServer(srv, hs)

	ln, err := net.Listen("tcp", cfg.GRPCListen)
	if err != nil {
		return fmt.Errorf("grpc_listen: %w", err)
	}
	errc := make(chan error, 2)
	go func() { errc <- srv.Serve(ln) }()

	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	web := &http.Server{
		Addr: cfg.MetricsListen, Handler: mux,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 120 * time.Second,
	}
	if cfg.MetricsListen != "" {
		webLn, err := net.Listen("tcp", cfg.MetricsListen)
		if err != nil {
			srv.Stop()
			return fmt.Errorf("metrics_listen: %w", err)
		}
		go func() { errc <- web.Serve(webLn) }()
	}
	hc.Ready()

	go loc.SweepEvery(ctx, 30*time.Second)
	if syncer == nil {
		go onSIGHUP(ctx, hup, func() { _, _ = holder.Reload() }) // logs and counts the result itself
	}
	log.Info("ratelimitd listening", "grpc", cfg.GRPCListen, "metrics", cfg.MetricsListen, "domains", len(cfg.Domains), "valkey", cfg.ValkeyAddr)

	if syncer != nil {
		syncCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			syncer.Run(syncCtx, func(s node.Snapshot) ([]string, error) {
				c, err := rls.Parse([]byte(s.Config))
				if err != nil {
					metrics.Reload(syncCtx, false)
					return nil, err
				}
				return holder.Apply(c), nil
			})
		}()
		defer func() { cancel(); <-done }() // it may be writing its cache
	}

	var serveErr error
	select {
	case serveErr = <-errc: // one listener failed: still drain the other
	case <-ctx.Done():
	}
	stop()
	hc.NotReady("shutting down")
	log.Info("shutting down", "drain", drainTimeout.String())
	hs.Shutdown() // health checks now say NOT_SERVING
	stopGRPC(srv, drainTimeout, log)
	return errors.Join(serveErr, web.Close()) // metrics stay up through the drain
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

// stopGRPC lets in-flight calls finish within timeout, then cuts the rest off.
func stopGRPC(srv *grpc.Server, timeout time.Duration, log *slog.Logger) {
	done := make(chan struct{})
	go func() {
		srv.GracefulStop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		log.Warn("drain timeout: closing remaining connections", "after", timeout.String())
		srv.Stop() // don't wait for done: it blocks until stuck handlers return
	}
}
