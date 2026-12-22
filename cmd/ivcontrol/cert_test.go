package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"log/slog"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// newPair returns a self-signed certificate for 127.0.0.1 and its key, in PEM.
func newPair(t *testing.T, serial int64) (cert, key []byte) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(serial), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, k.Public(), k)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
}

func writeFile(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCertReloader(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "c"), filepath.Join(dir, "k")
	put := func(serial int64) (key []byte) {
		t.Helper()
		c, k := newPair(t, serial)
		writeFile(t, certFile, c)
		writeFile(t, keyFile, k)
		return k
	}
	put(1)
	var logs bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logs, nil))

	synctest.Test(t, func(t *testing.T) {
		c, err := newCertReloader(certFile, keyFile, time.Minute, log)
		if err != nil {
			t.Fatal(err)
		}
		serves := func(when string, want int64) {
			t.Helper()
			got, err := c.Get(nil)
			if err != nil {
				t.Fatal(err)
			}
			leaf, err := x509.ParseCertificate(got.Certificate[0])
			if err != nil {
				t.Fatal(err)
			}
			if n := leaf.SerialNumber.Int64(); n != want {
				t.Errorf("%s: certificate %d, want %d", when, n, want)
			}
		}
		put(2)
		time.Sleep(59 * time.Second)
		serves("before the interval", 1)
		time.Sleep(2 * time.Second)
		serves("after the interval", 2)

		_, otherKey := newPair(t, 3)
		writeFile(t, keyFile, otherKey) // the certificate isn't written yet
		time.Sleep(time.Minute)
		for range 5 {
			serves("with a pair that doesn't match", 2)
		}
		if n := strings.Count(logs.String(), `"level":"ERROR"`); n != 1 {
			t.Errorf("%d errors logged, want 1:\n%s", n, logs.String())
		}
		put(4)
		time.Sleep(time.Minute)
		var wg sync.WaitGroup
		for range 50 {
			wg.Go(func() { _, _ = c.Get(nil) })
		}
		wg.Wait()
		serves("repaired", 4)
		time.Sleep(time.Minute)
		serves("unchanged", 4)
	})
	if n := strings.Count(logs.String(), "TLS certificate renewed"); n != 2 {
		t.Errorf("%d renewals logged, want 2:\n%s", n, logs.String())
	}
	if strings.Contains(logs.String(), "PRIVATE KEY") {
		t.Error("the log contains key material")
	}
}

// An intermediate certificate may be added, or arrive late in a file that is
// still being written. The first certificate is the same then.
func TestCertReloaderChain(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "c"), filepath.Join(dir, "k")
	leaf, key := newPair(t, 1)
	intermediate, _ := newPair(t, 2)
	writeFile(t, certFile, leaf)
	writeFile(t, keyFile, key)
	c, err := newCertReloader(certFile, keyFile, 0, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, certFile, append(leaf, intermediate...))
	if got, err := c.Get(nil); err != nil || len(got.Certificate) != 2 {
		t.Errorf("chain of %d, %v; want the completed chain of 2", len(got.Certificate), err)
	}
}

// Slow storage must hold up one handshake at most, not all of them.
func TestCertReloaderSlowStorage(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "c"), filepath.Join(dir, "k")
	cert, key := newPair(t, 1)
	writeFile(t, certFile, cert)
	writeFile(t, keyFile, key)
	synctest.Test(t, func(t *testing.T) {
		c, err := newCertReloader(certFile, keyFile, time.Second, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		load, loads := c.load, 0
		c.load = func() (tls.Certificate, error) {
			loads++
			time.Sleep(time.Hour)
			return load()
		}
		time.Sleep(time.Second)
		var wg sync.WaitGroup
		wg.Go(func() { _, _ = c.Get(nil) })
		synctest.Wait()
		for range 3 {
			begin := time.Now()
			if got, err := c.Get(nil); err != nil || got == nil || time.Since(begin) > 0 {
				t.Errorf("a handshake waited %v (%v)", time.Since(begin), err)
			}
			time.Sleep(time.Minute)
		}
		wg.Wait()
		if loads != 1 {
			t.Errorf("%d loads at the same time, want 1", loads)
		}
	})
}

func TestCertReloaderStart(t *testing.T) {
	if _, err := newCertReloader("missing", "missing", time.Minute, slog.New(slog.DiscardHandler)); err == nil {
		t.Error("missing files: no error")
	}
}

// A new certificate must reach real TLS clients too.
func TestCertReloaderServes(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "c"), filepath.Join(dir, "k")
	c, k := newPair(t, 7)
	writeFile(t, certFile, c)
	writeFile(t, keyFile, k)
	r, err := newCertReloader(certFile, keyFile, 0, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{GetCertificate: r.Get, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _ = conn.(*tls.Conn).Handshake(); _ = conn.Close() }()
		}
	}()
	dial := func(pemCert []byte) error {
		pool := x509.NewCertPool()
		pool.AppendCertsFromPEM(pemCert)
		conn, err := tls.Dial("tcp", ln.Addr().String(), &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12})
		if err == nil {
			_ = conn.Close()
		}
		return err
	}
	if err := dial(c); err != nil {
		t.Errorf("first certificate: %v", err)
	}
	c2, k2 := newPair(t, 8)
	writeFile(t, certFile, c2)
	writeFile(t, keyFile, k2)
	if err := dial(c2); err != nil {
		t.Errorf("renewed certificate: %v", err)
	}
}
