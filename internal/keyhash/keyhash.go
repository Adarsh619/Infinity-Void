// Package keyhash hashes secrets and client identifiers with a peppered
// HMAC-SHA-256, so API keys and IPs never reach storage in plain text.
package keyhash

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
)

// EnvVar is the environment variable holding the pepper.
const EnvVar = "IV_KEY_PEPPER"

// DevPepper is the DEV-ONLY default in deploy/compose/docker-compose.yml.
const DevPepper = "dev-only-pepper-change-me-0123456789"

const minPepperLen = 32

// WarnDevPepper logs, without the value, when the DEV-ONLY pepper is in use.
func WarnDevPepper(log *slog.Logger, pepper string) {
	if pepper == DevPepper {
		log.Warn(EnvVar + " is the DEV-ONLY default; set a real secret (openssl rand -hex 32) outside local dev")
	}
}

// Hasher computes hex(HMAC-SHA-256(pepper, s)). Safe for concurrent use.
type Hasher struct {
	pepper []byte
}

// New returns a Hasher. The pepper must be at least 32 bytes; it is copied.
func New(pepper []byte) (*Hasher, error) {
	if len(pepper) < minPepperLen {
		return nil, fmt.Errorf("keyhash: pepper must be at least %d bytes", minPepperLen)
	}
	return &Hasher{pepper: append([]byte(nil), pepper...)}, nil
}

// FromEnv builds a Hasher from IV_KEY_PEPPER. Errors name the variable but
// never include its value.
func FromEnv() (*Hasher, error) {
	v := os.Getenv(EnvVar)
	if v == "" {
		return nil, errors.New(EnvVar + " is not set")
	}
	// Rejected, not trimmed: a stray CR/LF would silently change every hash.
	if v != strings.TrimSpace(v) {
		return nil, errors.New(EnvVar + " has leading or trailing whitespace (check for a CRLF .env file)")
	}
	h, err := New([]byte(v))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", EnvVar, err)
	}
	return h, nil
}

// Sum returns the 64-char lowercase hex HMAC of s.
func (h *Hasher) Sum(s string) string {
	m := hmac.New(sha256.New, h.pepper)
	m.Write([]byte(s)) // hash.Hash.Write never returns an error
	return hex.EncodeToString(m.Sum(nil))
}
