// Package control is the control plane: versioned config documents and API
// keys in Postgres, with an audit log, behind an admin API.
package control

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("another version is active")
	ErrExists   = errors.New("already exists")
	ErrInvalid  = errors.New("text must be valid UTF-8 without NUL")

	// errNoChange makes write roll back and report success: nothing to record.
	errNoChange = errors.New("no change")
)

// Version is one stored config document, without its body.
type Version struct {
	Version   int64     `json:"version"`
	SHA256    string    `json:"sha256"`
	Comment   string    `json:"comment"`
	CreatedBy string    `json:"created_by"`
	CreatedAt time.Time `json:"created_at"`
	Active    bool      `json:"active"`
}

// Key is one API key's identity. Its hash never leaves the store.
type Key struct {
	ID        string     `json:"id"`
	Tenant    string     `json:"tenant"`
	CreatedBy string     `json:"created_by"`
	CreatedAt time.Time  `json:"created_at"`
	RevokedAt *time.Time `json:"revoked_at"`
}

// AuditEntry records one change.
type AuditEntry struct {
	ID     int64     `json:"id"`
	At     time.Time `json:"at"`
	Actor  string    `json:"actor"`
	Action string    `json:"action"` // config.create, config.activate, key.create, key.revoke
	Target string    `json:"target"` // "gateway/7" or a key id
}

// Store keeps the control plane's state in Postgres. Safe for concurrent use.
type Store struct {
	pool    *pgxpool.Pool
	timeout time.Duration // per call
}

// Open connects to the Postgres at url and brings its schema up to date.
// Errors never contain the URL, which holds a password.
func Open(ctx context.Context, url string) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil || url == "" { // pgx would fall back to defaults for ""
		return nil, errors.New("IV_DATABASE_URL is not a valid Postgres URL")
	}
	cfg.MaxConns = 10
	cfg.ConnConfig.ConnectTimeout = 5 * time.Second
	// Enforced by Postgres, in ms, so that a client that vanishes can't hold the
	// write lock. Store.timeout is our side, for when Postgres goes silent.
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = "5000"
	cfg.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = "5000"
	cfg.AfterConnect = func(_ context.Context, c *pgx.Conn) error {
		c.TypeMap().RegisterType(&pgtype.Type{
			Name: "timestamptz", OID: pgtype.TimestamptzOID, Codec: &pgtype.TimestamptzCodec{ScanLocation: time.UTC},
		})
		return nil
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("postgres: %w", err)
	}
	if err := migrate(ctx, pool); err != nil {
		closePool(pool)
		return nil, fmt.Errorf("postgres: %w", err)
	}
	return &Store{pool: pool, timeout: 5 * time.Second}, nil
}

// Close closes every connection.
func (s *Store) Close() { closePool(s.pool) }

// closePool gives up waiting after 2s: a silent Postgres would hold it for
// 15s, and the process is about to end anyway.
func closePool(pool *pgxpool.Pool) {
	done := make(chan struct{})
	go func() {
		pool.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}
}

// Ping reports whether Postgres answers.
func (s *Store) Ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	return s.pool.Ping(ctx)
}

// query runs a SELECT and collects its rows by column order.
func query[T any](ctx context.Context, s *Store, sql string, args ...any) ([]T, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, mapErr(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[T])
	return out, mapErr(err)
}

// mapErr turns errors a caller can act on into this package's own. Postgres's
// text for them is dropped: for a unique violation it shows the key's hash.
func mapErr(err error) error {
	var pg *pgconn.PgError
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ErrNotFound
	case errors.As(err, &pg) && pg.Code == "23505": // unique_violation
		return ErrExists
	case errors.As(err, &pg) && pg.Code == "22021": // character_not_in_repertoire
		return ErrInvalid
	}
	return err
}

// write runs one change and its audit row in a transaction. Incrementing seq
// comes first because it locks the state row: fn can read, decide and write
// without another writer in between.
//
// An error from a connection lost during COMMIT may hide a write that did
// happen; the audit log tells.
func (s *Store) write(ctx context.Context, actor, action string, fn func(ctx context.Context, tx pgx.Tx) (target string, err error)) error {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	// READ COMMITTED, whatever the database's default: queries after the lock
	// must see what the previous writer committed.
	err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if tag, err := tx.Exec(ctx, "UPDATE state SET seq = seq + 1"); err != nil {
			return err
		} else if tag.RowsAffected() != 1 {
			return errors.New("the state row is missing, so writes can't be ordered")
		}
		target, err := fn(ctx, tx)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "INSERT INTO audit_log (actor, action, target) VALUES ($1, $2, $3)", actor, action, target)
		return err
	})
	if errors.Is(err, errNoChange) {
		return nil
	}
	return mapErr(err)
}

const versionColumns = `c.version, c.sha256, c.comment, c.created_by, c.created_at, a.version IS NOT NULL
	FROM configs c LEFT JOIN active a ON a.kind = c.kind AND a.version = c.version`

// CreateVersion stores body as the next version of kind. If the same document
// is already stored, it returns that version and created is false.
func (s *Store) CreateVersion(ctx context.Context, actor, kind, body, comment string) (v Version, created bool, err error) {
	sum := sha256.Sum256([]byte(body))
	hash := hex.EncodeToString(sum[:])
	bySHA := func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, "SELECT "+versionColumns+" WHERE c.kind = $1 AND c.sha256 = $2", kind, hash)
		if err != nil {
			return err
		}
		v, err = pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Version])
		return err
	}
	err = s.write(ctx, actor, "config.create", func(ctx context.Context, tx pgx.Tx) (string, error) {
		switch err := bySHA(ctx, tx); {
		case err == nil:
			return "", errNoChange
		case !errors.Is(err, pgx.ErrNoRows):
			return "", err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO configs (kind, version, body, sha256, comment, created_by)
			SELECT $1, coalesce(max(version), 0) + 1, $2, $3, $4, $5 FROM configs WHERE kind = $1`,
			kind, body, hash, comment, actor); err != nil {
			return "", err
		}
		created = true
		err := bySHA(ctx, tx) // fills v, with the new number
		return target(kind, v.Version), err
	})
	if err != nil {
		return Version{}, false, err
	}
	return v, created, nil
}

func target(kind string, version int64) string { return fmt.Sprintf("%s/%d", kind, version) }

// Versions lists versions of kind older than before, newest first; 0 starts at the newest.
func (s *Store) Versions(ctx context.Context, kind string, before int64, limit int) ([]Version, error) {
	return query[Version](ctx, s, "SELECT "+versionColumns+
		" WHERE c.kind = $1 AND ($2::bigint = 0 OR c.version < $2) ORDER BY c.version DESC LIMIT $3", kind, before, limit)
}

// Body returns the document stored as version of kind.
func (s *Store) Body(ctx context.Context, kind string, version int64) (body string, err error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	err = s.pool.QueryRow(ctx, "SELECT body FROM configs WHERE kind = $1 AND version = $2", kind, version).Scan(&body)
	return body, mapErr(err)
}

// Activate makes version the active one if expected still is (0 = none). It
// returns the version that is active afterwards, also with ErrConflict.
func (s *Store) Activate(ctx context.Context, actor, kind string, version, expected int64) (active int64, err error) {
	err = s.write(ctx, actor, "config.activate", func(ctx context.Context, tx pgx.Tx) (string, error) {
		err := tx.QueryRow(ctx, "SELECT version FROM active WHERE kind = $1", kind).Scan(&active)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
		if active != expected {
			return "", ErrConflict
		}
		var exists bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT FROM configs WHERE kind = $1 AND version = $2)", kind, version).Scan(&exists); err != nil {
			return "", err
		}
		if !exists {
			return "", ErrNotFound
		}
		if active == version {
			return "", errNoChange
		}
		_, err = tx.Exec(ctx, "INSERT INTO active (kind, version) VALUES ($1, $2) ON CONFLICT (kind) DO UPDATE SET version = $2", kind, version)
		return target(kind, version), err
	})
	if err == nil {
		active = version
	}
	return active, err
}

const keyColumns = "id, tenant, created_by, created_at, revoked_at"

// AddKey stores a key by its hash. ErrExists means the id or the hash is taken.
func (s *Store) AddKey(ctx context.Context, actor, id, tenant, hash string) (k Key, err error) {
	err = s.write(ctx, actor, "key.create", func(ctx context.Context, tx pgx.Tx) (string, error) {
		rows, err := tx.Query(ctx, "INSERT INTO api_keys (id, tenant, hash, created_by) VALUES ($1, $2, $3, $4) RETURNING "+keyColumns,
			id, tenant, hash, actor)
		if err != nil {
			return "", err
		}
		k, err = pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Key])
		return id, err
	})
	if err != nil {
		return Key{}, err
	}
	return k, nil
}

// Keys lists keys with an id after the given one, by id; "" starts at the first.
func (s *Store) Keys(ctx context.Context, after string, limit int) ([]Key, error) {
	return query[Key](ctx, s, "SELECT "+keyColumns+" FROM api_keys WHERE id > $1 ORDER BY id LIMIT $2", after, limit)
}

// RevokeKey revokes a key for good. Revoking it again changes nothing.
func (s *Store) RevokeKey(ctx context.Context, actor, id string) error {
	return s.write(ctx, actor, "key.revoke", func(ctx context.Context, tx pgx.Tx) (string, error) {
		var revoked bool
		if err := tx.QueryRow(ctx, "SELECT revoked_at IS NOT NULL FROM api_keys WHERE id = $1", id).Scan(&revoked); err != nil {
			return "", err
		}
		if revoked {
			return "", errNoChange
		}
		_, err := tx.Exec(ctx, "UPDATE api_keys SET revoked_at = clock_timestamp() WHERE id = $1", id)
		return id, err
	})
}

// Audit lists entries older than before, newest first; 0 starts at the newest.
func (s *Store) Audit(ctx context.Context, before int64, limit int) ([]AuditEntry, error) {
	return query[AuditEntry](ctx, s, "SELECT id, at, actor, action, target FROM audit_log WHERE $1::bigint = 0 OR id < $1 ORDER BY id DESC LIMIT $2", before, limit)
}
