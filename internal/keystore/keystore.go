// Package keystore loads the API-key file. The file holds only
// HMAC-SHA-256 hashes of keys (see package keyhash), never keys themselves.
package keystore

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"

	"go.yaml.in/yaml/v3"
)

// Key is one active API key's identity.
type Key struct {
	ID      string
	Tenant  string
	Revoked bool
}

// Store maps key hashes to identities. It is read-only once built.
type Store struct {
	byHash map[string]Key
}

type fileKey struct {
	ID      string `yaml:"id"`
	Tenant  string `yaml:"tenant"`
	Hash    string `yaml:"hash"`
	Revoked bool   `yaml:"revoked"`
}

var (
	nameRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	hashRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
	lineRe = regexp.MustCompile(`line \d+`)
)

// ValidName reports whether s is a valid key id or tenant.
func ValidName(s string) bool { return nameRe.MatchString(s) }

// ValidHash reports whether s has the form of a stored key hash.
func ValidHash(s string) bool { return hashRe.MatchString(s) }

// Load reads and validates the key file. Unknown fields, duplicate ids or
// hashes, malformed hashes and extra YAML documents are errors.
func Load(path string) (*Store, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("keystore: %w", err)
	}
	var f struct {
		Keys []fileKey `yaml:"keys"`
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("keystore %s: no keys (file is empty)", path)
		}
		// YAML errors quote the file, which may hold a misplaced plaintext key,
		// and this error is logged: keep only the line number.
		at := lineRe.FindString(err.Error())
		if at == "" {
			at = "unknown line"
		}
		return nil, fmt.Errorf("keystore %s: invalid YAML or field at %s (details withheld: they can contain keys); each entry takes id, tenant, hash and revoked", path, at)
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("keystore %s: only one YAML document allowed", path)
	}
	if len(f.Keys) == 0 {
		return nil, fmt.Errorf("keystore %s: no keys", path)
	}

	s, ids := &Store{byHash: make(map[string]Key, len(f.Keys))}, map[string]bool{}
	for i, k := range f.Keys {
		if err := s.add(k.Hash, Key{ID: k.ID, Tenant: k.Tenant, Revoked: k.Revoked}, ids); err != nil {
			return nil, fmt.Errorf("keystore %s: keys[%d]: %w", path, i, err)
		}
	}
	return s, nil
}

// FromHashes builds a store from hashes and their keys, with Load's checks.
// No keys at all is valid here: every key is then unknown.
func FromHashes(keys map[string]Key) (*Store, error) {
	s, ids := &Store{byHash: make(map[string]Key, len(keys))}, map[string]bool{}
	for hash, k := range keys {
		if err := s.add(hash, k, ids); err != nil {
			return nil, fmt.Errorf("API keys: %w", err)
		}
	}
	return s, nil
}

// add checks one key and stores it. ids holds the ids so far. Errors never
// quote the hash or an invalid id: either may be a misplaced plaintext key.
func (s *Store) add(hash string, k Key, ids map[string]bool) error {
	switch {
	case !ValidName(k.ID):
		return fmt.Errorf("id must match %s", nameRe)
	case !ValidName(k.Tenant):
		return fmt.Errorf("(%s): tenant must match %s", k.ID, nameRe)
	case !ValidHash(hash):
		return fmt.Errorf("(%s): hash must be 64 lowercase hex chars", k.ID)
	case ids[k.ID]:
		return fmt.Errorf("duplicate id %q", k.ID)
	}
	if _, dup := s.byHash[hash]; dup {
		return fmt.Errorf("(%s): duplicate hash", k.ID)
	}
	ids[k.ID] = true
	s.byHash[hash] = k
	return nil
}

// Lookup returns the key for hash. Unknown and revoked keys both return false.
func (s *Store) Lookup(hash string) (Key, bool) {
	k, ok := s.byHash[hash]
	if !ok || k.Revoked {
		return Key{}, false
	}
	return k, true
}
