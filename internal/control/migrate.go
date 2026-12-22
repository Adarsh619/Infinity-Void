package control

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"path"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// migrationLock serialises migrations between ivcontrol processes ("ivmigr").
const migrationLock = 0x69766d696772

// migrate runs every migrations/NNNN_name.sql the database doesn't have yet.
// It is one transaction, so a failed migration leaves the schema as it was.
func migrate(ctx context.Context, pool *pgxpool.Pool) error {
	files, err := fs.Glob(migrationFiles, "migrations/*.sql") // sorted by name
	if err != nil {
		return err
	}
	return pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		// Waiting for another process or building an index may take a while.
		if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = 0"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", int64(migrationLock)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "CREATE TABLE IF NOT EXISTS schema_migrations (version integer PRIMARY KEY)"); err != nil {
			return err
		}
		var have int
		if err := tx.QueryRow(ctx, "SELECT coalesce(max(version), 0) FROM schema_migrations").Scan(&have); err != nil {
			return err
		}
		if have > len(files) {
			return fmt.Errorf("the database is newer (migration %d) than this ivcontrol (%d): upgrade ivcontrol", have, len(files))
		}
		for i, f := range files {
			n, err := strconv.Atoi(strings.SplitN(path.Base(f), "_", 2)[0])
			if err != nil || n != i+1 {
				return fmt.Errorf("migration %s: files must be numbered 0001, 0002, ... without gaps", f)
			}
			if n <= have {
				continue
			}
			sql, err := migrationFiles.ReadFile(f)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, string(sql)); err != nil {
				return fmt.Errorf("migration %s: %w", f, err)
			}
			if _, err := tx.Exec(ctx, "INSERT INTO schema_migrations (version) VALUES ($1)", n); err != nil {
				return err
			}
		}
		return nil
	})
}
