// Package nodetest is a fake control plane for tests of whole processes.
package nodetest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Adarsh619/infinity-void/internal/keyhash"
	"github.com/Adarsh619/infinity-void/internal/node"
)

// Key is the node key that a ControlPlane expects.
const Key = "NODEKEY"

// ControlPlane answers a poll once it has a snapshot that the node hasn't
// seen. Nodes must use keyhash.DevPepper.
type ControlPlane struct {
	t      *testing.T
	kind   string
	server *httptest.Server

	mu      sync.Mutex
	snap    *node.Snapshot
	reports []node.Report
}

// New starts a control plane for one node of the given kind.
func New(t *testing.T, kind string) *ControlPlane {
	c := &ControlPlane{t: t, kind: kind}
	c.server = httptest.NewServer(http.HandlerFunc(c.poll))
	t.Cleanup(c.Close)
	return c
}

func (c *ControlPlane) poll(w http.ResponseWriter, r *http.Request) {
	var rep node.Report
	if err := json.NewDecoder(r.Body).Decode(&rep); err != nil || rep.Kind != c.kind || r.Header.Get("Authorization") != "Bearer "+Key {
		c.t.Errorf("poll: %+v, %v, Authorization %q", rep, err, r.Header.Get("Authorization"))
	}
	c.mu.Lock()
	c.reports = append(c.reports, rep)
	c.mu.Unlock()
	for r.Context().Err() == nil {
		c.mu.Lock()
		snap := c.snap
		c.mu.Unlock()
		if snap != nil && snap.ETag != rep.ETag {
			_ = json.NewEncoder(w).Encode(snap)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Close stops the control plane, polls that wait included.
func (c *ControlPlane) Close() {
	c.server.CloseClientConnections()
	c.server.Close()
}

// Options are what a node needs to follow c.
func (c *ControlPlane) Options(stateDir string) node.Options {
	return node.Options{URL: c.server.URL, Name: "node-1", StateDir: stateDir, Key: Key}
}

// Publish makes config, with these plaintext API keys, the current snapshot.
func (c *ControlPlane) Publish(version int64, config string, keys ...string) {
	c.t.Helper()
	h, err := keyhash.New([]byte(keyhash.DevPepper))
	if err != nil {
		c.t.Fatal(err)
	}
	s := node.Snapshot{Kind: c.kind, Version: version, Config: config, PepperCheck: node.PepperCheck(h)}
	for _, k := range keys {
		s.Keys = append(s.Keys, node.Key{ID: strings.ToLower(k), Tenant: "t", Hash: h.Sum(k)})
	}
	s.ETag = s.Sum()
	c.mu.Lock()
	c.snap = &s
	c.mu.Unlock()
}

// Polls returns the number of polls so far, and the last report.
func (c *ControlPlane) Polls() (n int, last node.Report) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if n = len(c.reports); n > 0 {
		last = c.reports[n-1]
	}
	return n, last
}
