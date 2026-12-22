package main

import (
	"bytes"
	"crypto/tls"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"
)

// certReloader serves a certificate and picks up its replacement, because
// certificates often renew themselves every few weeks.
type certReloader struct {
	load     func() (tls.Certificate, error)
	interval time.Duration
	log      *slog.Logger

	mu      sync.Mutex
	cert    *tls.Certificate
	checked time.Time
	loading bool
}

func newCertReloader(certFile, keyFile string, interval time.Duration, log *slog.Logger) (*certReloader, error) {
	load := func() (tls.Certificate, error) { return tls.LoadX509KeyPair(certFile, keyFile) }
	cert, err := load()
	if err != nil {
		return nil, fmt.Errorf("-tls-cert, -tls-key: %w", err)
	}
	return &certReloader{load: load, interval: interval, log: log, cert: &cert, checked: time.Now()}, nil
}

// Get is a tls.Config.GetCertificate. It reads the files at most once per
// interval and keeps the old certificate if the new one doesn't load. Only one
// handshake waits for the files; the others get the current certificate.
func (c *certReloader) Get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.loading || time.Since(c.checked) < c.interval {
		return c.cert, nil
	}
	c.loading = true
	c.mu.Unlock()
	cert, err := c.load()
	c.mu.Lock()
	c.loading, c.checked = false, time.Now()
	if err != nil {
		c.log.Error("TLS certificate not reloaded; keeping the old one", "err", err)
	} else if !slices.EqualFunc(cert.Certificate, c.cert.Certificate, bytes.Equal) { // the whole chain
		c.cert = &cert
		c.log.Info("TLS certificate renewed", "expires", cert.Leaf.NotAfter)
	}
	return c.cert, nil
}
