package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Adarsh619/infinity-void/internal/node"
)

// Node is one gateway or ratelimitd, as it last reported.
type Node struct {
	Kind            string    `json:"kind"`
	Name            string    `json:"name"`
	Version         int64     `json:"version"`
	ActiveVersion   int64     `json:"active_version"` // 0 = none
	Error           string    `json:"error"`
	RestartRequired []string  `json:"restart_required"`
	KeyID           string    `json:"key_id"` // the node key it used
	LastSeen        time.Time `json:"last_seen"`
}

// Seq returns a number that grows with every change.
func (s *Store) Seq(ctx context.Context) (seq int64, err error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	err = s.pool.QueryRow(ctx, "SELECT seq FROM state").Scan(&seq)
	return seq, err
}

// Snapshot returns what nodes of kind should run, and the seq it belongs to.
// ErrNotFound means that no version is active; seq is valid then too. ETag and
// PepperCheck are left empty.
func (s *Store) Snapshot(ctx context.Context, kind string) (snap node.Snapshot, seq int64, err error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	// REPEATABLE READ: all queries see the same moment.
	err = pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, "SELECT seq FROM state").Scan(&seq); err != nil {
			return err
		}
		snap = node.Snapshot{Kind: kind}
		if err := tx.QueryRow(ctx, "SELECT version, body FROM active JOIN configs USING (kind, version) WHERE kind = $1", kind).
			Scan(&snap.Version, &snap.Config); err != nil {
			return err
		}
		if kind != "gateway" {
			return nil
		}
		rows, err := tx.Query(ctx, "SELECT id, tenant, hash FROM api_keys WHERE revoked_at IS NULL ORDER BY id")
		if err != nil {
			return err
		}
		snap.Keys, err = pgx.CollectRows(rows, pgx.RowToStructByPos[node.Key])
		return err
	})
	return snap, seq, mapErr(err)
}

// ReportNode records what a node says about itself, and forgets nodes that
// haven't reported for a week.
func (s *Store) ReportNode(ctx context.Context, keyID string, r node.Report) error {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	restart := r.RestartRequired
	if restart == nil {
		restart = []string{} // not NULL
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO nodes (kind, name, version, error, restart_required, key_id, last_seen)
		VALUES ($1, $2, $3, $4, $5, $6, now())
		ON CONFLICT (kind, name) DO UPDATE SET version = excluded.version, error = excluded.error,
			restart_required = excluded.restart_required, key_id = excluded.key_id, last_seen = excluded.last_seen`,
		r.Kind, r.Node, r.Version, r.Error, restart, keyID); err != nil {
		return mapErr(err)
	}
	_, err := s.pool.Exec(ctx, "DELETE FROM nodes WHERE last_seen < now() - interval '7 days'")
	return mapErr(err)
}

// Nodes lists every known node by kind and name.
func (s *Store) Nodes(ctx context.Context) ([]Node, error) {
	return query[Node](ctx, s, `SELECT n.kind, n.name, n.version, coalesce(a.version, 0), n.error, n.restart_required, n.key_id, n.last_seen
		FROM nodes n LEFT JOIN active a USING (kind) ORDER BY n.kind, n.name`)
}

// StopWaiting answers every waiting poll with "no change", now and from now
// on, so that they don't hold up a shutdown.
func (a *API) StopWaiting() { a.stopOnce.Do(func() { close(a.stopping) }) }

// latest is the newest snapshot of one kind, encoded once for all nodes:
// reading every key again for each of them would swamp the database.
type latest struct {
	lock  chan struct{} // held while reading or building; a channel, so that waiting can time out
	built bool
	seq   int64
	etag  string // "" = no version is active
	body  []byte
}

// current returns the snapshot of kind as of seq or later.
func (a *API) current(ctx context.Context, kind string, seq int64) (latest, error) {
	ctx, cancel := context.WithTimeout(ctx, a.store.timeout) // for the lock and the build together
	defer cancel()
	l := a.latest[kind]
	select {
	case l.lock <- struct{}{}:
		defer func() { <-l.lock }()
	case <-ctx.Done():
		return latest{}, ctx.Err()
	}
	if l.built && l.seq == seq { // not >=: restoring a backup moves seq back
		return *l, nil
	}
	snap, seen, err := a.snapshot(ctx, kind)
	switch {
	case errors.Is(err, ErrNotFound):
		l.etag, l.body = "", nil
	case err != nil:
		return latest{}, err
	default:
		snap.PepperCheck = node.PepperCheck(a.h)
		snap.ETag = snap.Sum()
		body, err := json.Marshal(snap)
		if err != nil {
			return latest{}, err
		}
		l.etag, l.body = snap.ETag, body
	}
	l.built, l.seq = true, seen
	return *l, nil
}

// poll records what the node runs, then answers as soon as there is a
// snapshot that differs from the one it has, or after pollWait.
func (a *API) poll(w http.ResponseWriter, r *http.Request, actor string) {
	var rep node.Report
	if !readJSON(w, r, maxPoll, &rep) {
		return
	}
	if _, ok := kinds[rep.Kind]; !ok || !node.ValidName(rep.Node) || rep.Version < 0 {
		writeError(w, 400, "bad_request", "kind must be gateway or ratelimitd, node 1 to 253 letters, digits, . _ or -, and version not negative")
		return
	}
	if len(rep.RestartRequired) > maxSettings || slices.ContainsFunc(rep.RestartRequired, func(s string) bool { return len(s) > maxSettingLen }) {
		writeError(w, 400, "bad_request", fmt.Sprintf("restart_required takes at most %d names of %d bytes", maxSettings, maxSettingLen))
		return
	}
	if len(rep.Error) > maxDetail {
		rep.Error = strings.ToValidUTF8(rep.Error[:maxDetail], "")
	}
	ctx := r.Context()
	if err := a.store.ReportNode(ctx, actor, rep); err != nil {
		a.storeError(w, r, err)
		return
	}

	wait := time.NewTimer(a.pollWait)
	defer wait.Stop()
	// shortcut: every waiting node reads seq once a second; share one reader
	// per process when there are thousands of nodes.
	tick := time.NewTicker(a.pollEvery)
	defer tick.Stop()
	seq, err := a.store.Seq(ctx)
	for {
		if err != nil {
			a.storeError(w, r, err)
			return
		}
		var l latest
		if l, err = a.current(ctx, rep.Kind, seq); err != nil {
			continue
		}
		if l.etag != "" && l.etag != rep.ETag {
			if id, ok := a.authenticate(r); !ok || (id.Tenant != admin && id.Tenant != nodeRole) { // removed while it waited
				writeError(w, 401, "unauthorized", "this key no longer works")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(l.body)
			return
		}
		for seq = l.seq; err == nil && seq == l.seq; {
			select {
			case <-tick.C:
				seq, err = a.store.Seq(ctx)
			case <-wait.C:
				if l.etag == "" {
					writeError(w, 404, "no_active_config", "no version of this kind is active yet")
					return
				}
				w.WriteHeader(http.StatusNoContent)
				return
			case <-a.stopping:
				w.WriteHeader(http.StatusNoContent)
				return
			case <-ctx.Done():
				err = ctx.Err()
			}
		}
	}
}

func (a *API) listNodes(w http.ResponseWriter, r *http.Request, _ string) {
	ns, err := a.store.Nodes(r.Context())
	if err != nil {
		a.storeError(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]any{"nodes": ns})
}
