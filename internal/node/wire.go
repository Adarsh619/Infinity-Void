// Package node is what a gateway or ratelimitd and the control plane say to
// each other.
package node

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"

	"github.com/Adarsh619/infinity-void/internal/keyhash"
)

// Key is one API key as the gateways need it: its hash, never the key.
type Key struct {
	ID     string `json:"id"`
	Tenant string `json:"tenant"`
	Hash   string `json:"hash"`
}

// Snapshot is everything a node runs from. Give a new field omitempty: until
// it is used, old and new ivcontrol copies then still agree on the ETag.
type Snapshot struct {
	ETag        string `json:"etag"` // Sum of the rest
	Kind        string `json:"kind"` // gateway or ratelimitd
	Version     int64  `json:"version"`
	Config      string `json:"config"` // the YAML document
	PepperCheck string `json:"pepper_check"`
	Keys        []Key  `json:"keys,omitempty"` // for gateways, by id, without revoked ones
}

// Report is the body of a poll: what the node runs, and what it has seen.
type Report struct {
	Kind            string   `json:"kind"`
	Node            string   `json:"node"`
	ETag            string   `json:"etag"`    // the last snapshot received, usable or not
	Version         int64    `json:"version"` // the config version it runs; 0 = none
	Error           string   `json:"error"`   // why it couldn't use the snapshot in ETag
	RestartRequired []string `json:"restart_required"`
}

var nameRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,253}$`) // fits any host name

// ValidName reports whether s can name a node.
func ValidName(s string) bool { return nameRe.MatchString(s) }

// PepperCheck lets a node find out that its pepper differs from the control
// plane's, which would make every API key fail.
func PepperCheck(h *keyhash.Hasher) string { return h.Sum("iv-pepper-check") }

// Sum returns the ETag that belongs to s: the same content has the same sum.
func (s Snapshot) Sum() string {
	s.ETag = ""
	b, err := json.Marshal(s)
	if err != nil {
		panic(err) // strings and integers always encode
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
