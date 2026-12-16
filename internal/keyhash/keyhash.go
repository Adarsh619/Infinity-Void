// Package keyhash hashes secrets and client identifiers with a peppered
// HMAC-SHA-256, so API keys and IPs never reach storage in plain text.
package keyhash

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
)

// EnvVar is the environment variable holding the pepper.
const EnvVar = "IV_KEY_PEPPER"

const minPepperLen = 32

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
