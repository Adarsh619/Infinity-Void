// Command ivcontrol serves the control plane's admin API: versioned config
// documents, API keys and an audit log, stored in Postgres.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	promexp "go.opentelemetry.io/otel/exporters/prometheus"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/Adarsh619/infinity-void/internal/control"
	"github.com/Adarsh619/infinity-void/internal/keyhash"
	"github.com/Adarsh619/infinity-void/internal/keystore"
	"github.com/Adarsh619/infinity-void/internal/obs"
)

// drainTimeout bounds graceful shutdown; Compose's stop_grace_period (15s) is longer.
const drainTimeout = 10 * time.Second

// options are the settings that are not secret. Secrets come from the environment.
type options struct {
	listen, metricsListen string
	adminKeysFile         string
	tlsCert, tlsKey       string
	allowPlaintext        bool
}

func main() {
	var o options
	flag.StringVar(&o.listen, "listen", "127.0.0.1:8090", "admin API address; beyond loopback it needs TLS or -allow-plaintext")
	flag.StringVar(&o.metricsListen, "metrics-listen", "", "address for /metrics and /healthz, without authentication (empty = off)")
	flag.StringVar(&o.adminKeysFile, "admin-keys-file", "/etc/infinity-void/admin-keys.yaml", "admin key file; an entry's tenant is its role")
	flag.StringVar(&o.tlsCert, "tls-cert", "", "TLS certificate file (PEM); a renewed one is picked up within a minute")
	flag.StringVar(&o.tlsKey, "tls-key", "", "TLS private key file (PEM)")
	flag.BoolVar(&o.allowPlaintext, "allow-plaintext", false, "serve plain HTTP beyond loopback; only behind a proxy that terminates TLS")
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	if flag.NArg() > 0 { // flag stops at the first one and would ignore the flags after it
		err = errors.New("unexpected argument; write boolean flags as -flag or -flag=false")
	} else {
		err = run(ctx, stop, o, log)
	}
	if err != nil {
		log.Error("ivcontrol stopped", "err", err)
		os.Exit(1)
	}
}

// checkListen refuses to send admin keys over a network in plain text.
func checkListen(addr, cert, key string, plaintext bool) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("-listen: %w", err)
	}
	if (cert == "") != (key == "") {
		return errors.New("-tls-cert and -tls-key must be set together")
	}
	if cert != "" || plaintext || host == "localhost" || net.ParseIP(host).IsLoopback() {
		return nil
	}
	return fmt.Errorf("-listen %s is reachable from the network: set -tls-cert and -tls-key, or -allow-plaintext behind a proxy that terminates TLS", addr)
}

// run serves until ctx ends; stop restores default signal handling so a
// second Ctrl-C / SIGTERM during the drain exits at once.
func run(ctx context.Context, stop func(), o options, log *slog.Logger) error {
	// Before any slow startup work: an unhandled SIGHUP would end the process.
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)

	if err := checkListen(o.listen, o.tlsCert, o.tlsKey, o.allowPlaintext); err != nil {
		return err
	}
	var tlsCfg *tls.Config
	if o.tlsCert != "" {
		cert, err := newCertReloader(o.tlsCert, o.tlsKey, time.Minute, log)
		if err != nil {
			return err
		}
		tlsCfg = &tls.Config{GetCertificate: cert.Get, MinVersion: tls.VersionTLS12}
	}
	hasher, err := keyhash.FromEnv()
	if err != nil {
		return err
	}
	keyhash.WarnDevPepper(log, os.Getenv(keyhash.EnvVar))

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

	var admins atomic.Pointer[keystore.Store]
	loadAdmins := func() error {
		s, err := keystore.Load(o.adminKeysFile)
		if err == nil {
			admins.Store(s)
		}
		return err
	}
	if err := loadAdmins(); err != nil {
		return err
	}

	log.Info("connecting to postgres and updating its schema") // may wait for another ivcontrol
	store, err := control.Open(ctx, os.Getenv("IV_DATABASE_URL"))
	if err != nil {
		return err
	}
	defer store.Close() // runs after the drain: in-flight requests still reach Postgres

	handler := control.NewAPI(store, admins.Load, hasher, metrics, log)
	api := newServer(handler, log)
	api.RegisterOnShutdown(handler.StopWaiting)
	api.TLSConfig = tlsCfg
	ln, err := net.Listen("tcp", o.listen)
	if err != nil {
		return err
	}
	errc := make(chan error, 2)
	go func() {
		if tlsCfg != nil {
			errc <- api.ServeTLS(ln, "", "")
		} else {
			errc <- api.Serve(ln)
		}
	}()

	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	web := newServer(mux, log)
	web.Addr = o.metricsListen
	if o.metricsListen != "" {
		go func() { errc <- web.ListenAndServe() }()
	}

	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-hup:
				err := loadAdmins()
				metrics.Reload(ctx, err == nil)
				if err != nil {
					log.Error("admin keys not reloaded; keeping the old ones", "err", err)
				} else {
					log.Info("admin keys reloaded")
				}
			}
		}
	}()
	log.Info("ivcontrol listening", "addr", o.listen, "tls", tlsCfg != nil, "metrics", o.metricsListen)

	var serveErr error
	select {
	case serveErr = <-errc: // one listener failed: still drain the other
	case <-ctx.Done():
	}
	stop()
	log.Info("shutting down", "drain", drainTimeout.String())
	drain, cancel := context.WithTimeout(context.Background(), drainTimeout)
	defer cancel()
	err = api.Shutdown(drain)
	if errors.Is(err, context.DeadlineExceeded) {
		log.Warn("drain timeout: closing remaining connections", "after", drainTimeout.String())
		err = api.Close()
	}
	return errors.Join(serveErr, err, web.Close()) // metrics stay up through the drain
}

func newServer(h http.Handler, log *slog.Logger) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn), // failed TLS handshakes, as JSON too
	}
}
