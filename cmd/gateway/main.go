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
	"syscall"
	"time"

	"github.com/Adarsh619/infinity-void/internal/config"
	"github.com/Adarsh619/infinity-void/internal/gateway"
	"github.com/Adarsh619/infinity-void/internal/limiter"
	"github.com/Adarsh619/infinity-void/internal/limiter/local"
	"github.com/Adarsh619/infinity-void/internal/limiter/valkey"
)

func main() {
	cfgPath := flag.String("config", "/etc/infinity-void/gateway.yaml", "path to gateway.yaml")
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, *cfgPath, log); err != nil {
		log.Error("gateway stopped", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, cfgPath string, log *slog.Logger) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}

	client := valkey.NewClient(cfg.ValkeyAddr) // ContextTimeoutEnabled: store timeout really bounds calls
	defer func() { _ = client.Close() }()

	// shortcut: the local stage reuses the route policy, so it only denies once a key
	// has spent its whole burst on this node; add a separate local policy in Phase 2.
	loc := local.New(nil)
	lim := &limiter.Tiered{Local: loc, Global: valkey.New(client, cfg.StoreTimeout)}

	h, err := gateway.New(cfg, lim)
	if err != nil {
		return err
	}

	go sweep(ctx, loc)

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("gateway listening", "addr", cfg.Listen, "routes", len(cfg.Routes), "valkey", cfg.ValkeyAddr)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down", "drain", "10s")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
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
