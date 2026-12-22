//go:build integration

package control

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// Run with a throwaway Postgres:
//
//	docker run -d --name iv-postgres -p 127.0.0.1:15432:5432 -e POSTGRES_PASSWORD=test public.ecr.aws/docker/library/postgres:18
//	IV_TEST_DATABASE_URL=postgres://postgres:test@localhost:15432/postgres go test -tags=integration ./internal/control/
func baseURL(t *testing.T) string {
	t.Helper()
	u := os.Getenv("IV_TEST_DATABASE_URL")
	if u == "" {
		t.Fatal("IV_TEST_DATABASE_URL is not set") // not a skip: CI must not pass without these tests
	}
	return u
}

// newURL returns a URL for a new, empty schema that only this test uses.
func newURL(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, baseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("t_%d", time.Now().UnixNano())
	if _, err := conn.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = conn.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		_ = conn.Close(ctx)
	})
	u, err := url.Parse(baseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), newURL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func exec(t *testing.T, s *Store, sql string) {
	t.Helper()
	if _, err := s.pool.Exec(context.Background(), sql); err != nil {
		t.Fatal(err)
	}
}

func count(t *testing.T, s *Store, sql string) (n int64) {
	t.Helper()
	if err := s.pool.QueryRow(context.Background(), sql).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func seq(t *testing.T, s *Store) int64 { t.Helper(); return count(t, s, "SELECT seq FROM state") }

func addVersion(t *testing.T, s *Store, kind, body string) Version {
	t.Helper()
	v, created, err := s.CreateVersion(context.Background(), "alice", kind, body, "")
	if err != nil || !created {
		t.Fatalf("CreateVersion: created=%v err=%v", created, err)
	}
	return v
}

func actions(t *testing.T, s *Store) (out []string) { // oldest first
	t.Helper()
	es, err := s.Audit(context.Background(), 0, 200)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range es {
		out = append([]string{e.Actor + " " + e.Action + " " + e.Target}, out...)
	}
	return out
}

func TestMigrateTwiceAndConcurrently(t *testing.T) {
	files, err := fs.Glob(migrationFiles, "migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	u := newURL(t)
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			s, err := Open(context.Background(), u)
			if err != nil {
				t.Error(err)
				return
			}
			s.Close()
		})
	}
	wg.Wait()
	s, err := Open(context.Background(), u)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if n := count(t, s, "SELECT count(*) FROM schema_migrations"); n != int64(len(files)) {
		t.Errorf("%d migrations recorded, want %d", n, len(files))
	}
	if err := s.Ping(context.Background()); err != nil {
		t.Error(err)
	}
}

func TestMigrateNewerDatabase(t *testing.T) {
	u := newURL(t)
	s, err := Open(context.Background(), u)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	exec(t, s, "INSERT INTO schema_migrations (version) VALUES (9999)")
	if _, err := Open(context.Background(), u); err == nil || !strings.Contains(err.Error(), "newer") {
		t.Fatalf("err = %v, want one saying the database is newer", err)
	}
}

func TestVersions(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	first, created, err := s.CreateVersion(ctx, "alice", "gateway", "a: 1", "first try")
	if err != nil || !created || first.Version != 1 || first.Comment != "first try" || first.CreatedBy != "alice" || first.Active {
		t.Fatalf("first = %+v created=%v err=%v", first, created, err)
	}
	if want := fmt.Sprintf("%x", sha256.Sum256([]byte("a: 1"))); first.SHA256 != want {
		t.Errorf("sha256 = %q, want %q", first.SHA256, want)
	}
	if d := time.Since(first.CreatedAt); d < -time.Minute || d > time.Minute || first.CreatedAt.Location() != time.UTC {
		t.Errorf("created_at = %v, want now in UTC", first.CreatedAt)
	}
	if v := addVersion(t, s, "ratelimitd", "a: 1"); v.Version != 1 {
		t.Errorf("another kind starts at %d, want 1", v.Version)
	}
	for i := 2; i <= 5; i++ {
		if v := addVersion(t, s, "gateway", fmt.Sprintf("a: %d", i)); v.Version != int64(i) {
			t.Errorf("version %d, want %d", v.Version, i)
		}
	}

	before := seq(t, s)
	again, created, err := s.CreateVersion(ctx, "bob", "gateway", "a: 1", "same document")
	if err != nil || created || !reflect.DeepEqual(again, first) {
		t.Errorf("identical document: %+v created=%v err=%v, want the first version", again, created, err)
	}
	if seq(t, s) != before || len(actions(t, s)) != 6 {
		t.Error("an identical document was recorded as a change")
	}

	var got []int64
	for next := int64(0); ; {
		page, err := s.Versions(ctx, "gateway", next, 2)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		for _, v := range page {
			got = append(got, v.Version)
		}
		next = page[len(page)-1].Version
	}
	if !reflect.DeepEqual(got, []int64{5, 4, 3, 2, 1}) {
		t.Errorf("paged versions = %v", got)
	}

	if body, err := s.Body(ctx, "gateway", 3); err != nil || body != "a: 3" {
		t.Errorf("Body = %q, %v", body, err)
	}
	if _, err := s.Body(ctx, "gateway", 6); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown version: %v, want ErrNotFound", err)
	}
}

func TestActivate(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	addVersion(t, s, "gateway", "a: 1")
	addVersion(t, s, "gateway", "a: 2")
	for _, tc := range []struct {
		version, expected, active int64
		err                       error
	}{
		{1, 7, 0, ErrConflict}, // nothing is active yet
		{1, 0, 1, nil},         // first activation
		{2, 0, 1, ErrConflict}, // someone else activated 1
		{2, 1, 2, nil},         // forward
		{9, 2, 2, ErrNotFound}, // no such version
		{1, 2, 1, nil},         // rollback
	} {
		active, err := s.Activate(ctx, "alice", "gateway", tc.version, tc.expected)
		if !errors.Is(err, tc.err) || active != tc.active {
			t.Errorf("Activate(%d, expected %d) = %d, %v; want %d, %v", tc.version, tc.expected, active, err, tc.active, tc.err)
		}
	}
	vs, err := s.Versions(ctx, "gateway", 0, 10)
	if err != nil || len(vs) != 2 || vs[0].Active || !vs[1].Active {
		t.Errorf("versions = %+v, %v; want only version 1 active", vs, err)
	}

	// Activating what is already active changes nothing.
	before := seq(t, s)
	if active, err := s.Activate(ctx, "alice", "gateway", 1, 1); err != nil || active != 1 || seq(t, s) != before {
		t.Errorf("no-op activation: %d, %v, seq %d -> %d", active, err, before, seq(t, s))
	}
	want := []string{
		"alice config.create gateway/1", "alice config.create gateway/2",
		"alice config.activate gateway/1", "alice config.activate gateway/2", "alice config.activate gateway/1",
	}
	if got := actions(t, s); !reflect.DeepEqual(got, want) {
		t.Errorf("audit = %q, want %q", got, want)
	}
}

func TestActivateRace(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	for i := range 10 {
		addVersion(t, s, "gateway", fmt.Sprintf("a: %d", i))
	}
	before := len(actions(t, s))
	var wg sync.WaitGroup
	errs := make([]error, 10)
	for i := range errs {
		wg.Go(func() { _, errs[i] = s.Activate(ctx, "alice", "gateway", int64(i+1), 0) })
	}
	wg.Wait()
	won := 0
	for _, err := range errs {
		if err == nil {
			won++
		} else if !errors.Is(err, ErrConflict) {
			t.Errorf("loser got %v, want ErrConflict", err)
		}
	}
	if won != 1 || len(actions(t, s)) != before+1 {
		t.Errorf("%d activations won with %d audit rows, want 1 and 1", won, len(actions(t, s))-before)
	}
}

func TestKeys(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	h := func(c string) string { return strings.Repeat(c, 64) }
	for _, k := range []struct{ id, hash string }{{"b", h("b")}, {"a", h("a")}, {"c", h("c")}} {
		got, err := s.AddKey(ctx, "alice", k.id, "acme", k.hash)
		if err != nil || got.ID != k.id || got.Tenant != "acme" || got.CreatedBy != "alice" || got.RevokedAt != nil {
			t.Fatalf("AddKey = %+v, %v", got, err)
		}
	}
	if _, err := s.AddKey(ctx, "alice", "a", "acme", h("d")); !errors.Is(err, ErrExists) {
		t.Errorf("repeated id: %v, want ErrExists", err)
	}
	if _, err := s.AddKey(ctx, "alice", "d", "acme", h("a")); !errors.Is(err, ErrExists) {
		t.Errorf("repeated hash: %v, want ErrExists", err)
	}

	ids := func(after string, limit int) (out []string) {
		ks, err := s.Keys(ctx, after, limit)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range ks {
			out = append(out, k.ID)
		}
		return out
	}
	if got := ids("", 2); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Errorf("first page = %v", got)
	}
	if got := ids("b", 2); !reflect.DeepEqual(got, []string{"c"}) {
		t.Errorf("second page = %v", got)
	}

	for range 2 {
		if err := s.RevokeKey(ctx, "bob", "b"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RevokeKey(ctx, "bob", "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown key: %v, want ErrNotFound", err)
	}
	if ks, _ := s.Keys(ctx, "a", 1); len(ks) != 1 || ks[0].RevokedAt == nil {
		t.Errorf("b = %+v, want revoked", ks)
	}
	want := []string{"alice key.create b", "alice key.create a", "alice key.create c", "bob key.revoke b"}
	if got := actions(t, s); !reflect.DeepEqual(got, want) {
		t.Errorf("audit = %q, want %q", got, want)
	}
}

// A write that can't be audited must not happen.
func TestWritesAreAtomic(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	addVersion(t, s, "gateway", "a: 1")
	if _, err := s.AddKey(ctx, "alice", "k", "acme", strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	exec(t, s, `CREATE FUNCTION fail() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'disk full'; END $$`)
	exec(t, s, `CREATE TRIGGER fail BEFORE INSERT ON audit_log FOR EACH ROW EXECUTE FUNCTION fail()`)
	state := func() [5]int64 {
		return [5]int64{
			seq(t, s), count(t, s, "SELECT count(*) FROM configs"), count(t, s, "SELECT count(*) FROM active"),
			count(t, s, "SELECT count(*) FROM api_keys"), count(t, s, "SELECT count(*) FROM api_keys WHERE revoked_at IS NOT NULL"),
		}
	}
	before := state()
	for name, write := range map[string]func() error{
		"create version": func() error { _, _, err := s.CreateVersion(ctx, "alice", "gateway", "a: 2", ""); return err },
		"activate":       func() error { _, err := s.Activate(ctx, "alice", "gateway", 1, 0); return err },
		"add key":        func() error { _, err := s.AddKey(ctx, "alice", "k2", "acme", strings.Repeat("b", 64)); return err },
		"revoke key":     func() error { return s.RevokeKey(ctx, "alice", "k") },
	} {
		if err := write(); err == nil {
			t.Errorf("%s succeeded without an audit row", name)
		}
		if after := state(); after != before {
			t.Errorf("%s left a trace: %v -> %v", name, before, after)
		}
	}
}

func TestSeqAdvances(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	if got := seq(t, s); got != 0 {
		t.Fatalf("seq starts at %d", got)
	}
	addVersion(t, s, "gateway", "a: 1")
	_, _ = s.Activate(ctx, "alice", "gateway", 1, 0)
	_, _ = s.AddKey(ctx, "alice", "k", "acme", strings.Repeat("a", 64))
	_ = s.RevokeKey(ctx, "alice", "k")
	if got := seq(t, s); got != 4 {
		t.Errorf("seq = %d after 4 writes", got)
	}
	_, _ = s.Versions(ctx, "gateway", 0, 1)
	_, _ = s.Keys(ctx, "", 1)
	_ = actions(t, s)
	if got := seq(t, s); got != 4 {
		t.Errorf("reads moved seq to %d", got)
	}
}

func TestHistoryIsAppendOnly(t *testing.T) {
	s := newStore(t)
	addVersion(t, s, "gateway", "a: 1")
	for _, sql := range []string{
		"UPDATE audit_log SET actor = 'mallory'", "DELETE FROM audit_log", "TRUNCATE audit_log",
		"UPDATE configs SET body = 'x'", "DELETE FROM configs", "TRUNCATE configs CASCADE",
	} {
		if _, err := s.pool.Exec(context.Background(), sql); err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Errorf("%s: err = %v, want append-only", sql, err)
		}
	}
	if len(actions(t, s)) != 1 {
		t.Error("history changed")
	}
}

func TestOpenErrorsOmitPassword(t *testing.T) {
	u, err := url.Parse(baseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	for name, bad := range map[string]string{
		"empty":        "",
		"not a URL":    "hunter2",
		"bad port":     "postgres://bob:hunter2@localhost:port/db",
		"bad escape":   "postgres://bob:hunter2%zz@localhost/db",
		"bad option":   "postgres://bob:hunter2@localhost/db?pool_max_conns=x",
		"closed port":  "postgres://bob:hunter2@127.0.0.1:1/db",
		"unknown user": "postgres://nobody:hunter2@" + u.Host + "/postgres",
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		s, err := Open(ctx, bad)
		cancel()
		if err == nil {
			s.Close()
			t.Errorf("%s: Open worked", name)
		} else if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: the error shows the password: %v", name, err)
		}
	}
}

// Kinds are independent: same numbers and documents, separate state.
func TestKindsAreSeparate(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	addVersion(t, s, "gateway", "a: 1")
	addVersion(t, s, "gateway", "a: 2")
	addVersion(t, s, "ratelimitd", "r: 1")
	if _, err := s.Activate(ctx, "alice", "gateway", 1, 0); err != nil {
		t.Fatal(err)
	}
	if vs, err := s.Versions(ctx, "ratelimitd", 0, 10); err != nil || len(vs) != 1 || vs[0].Active {
		t.Errorf("ratelimitd versions = %+v, %v; want one, not active", vs, err)
	}
	if body, err := s.Body(ctx, "ratelimitd", 1); err != nil || body != "r: 1" {
		t.Errorf("ratelimitd/1 = %q, %v", body, err)
	}
	if _, err := s.Activate(ctx, "alice", "ratelimitd", 2, 0); !errors.Is(err, ErrNotFound) {
		t.Errorf("activated the other kind's version: %v", err)
	}
	if active, err := s.Activate(ctx, "alice", "ratelimitd", 1, 0); err != nil || active != 1 {
		t.Errorf("ratelimitd activation = %d, %v", active, err)
	}
}

func TestAuditPaging(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	for i := range 5 {
		addVersion(t, s, "gateway", fmt.Sprintf("a: %d", i))
	}
	first, err := s.Audit(ctx, 0, 2)
	if err != nil || len(first) != 2 || first[0].Target != "gateway/5" || first[1].Target != "gateway/4" {
		t.Fatalf("first page = %+v, %v", first, err)
	}
	next, err := s.Audit(ctx, first[1].ID, 2)
	if err != nil || len(next) != 2 || next[0].Target != "gateway/3" {
		t.Fatalf("second page = %+v, %v", next, err)
	}
}

// Whatever a client can send must give a clear error, not a server failure.
func TestOddInput(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	const big = int64(1) << 40
	if vs, err := s.Versions(ctx, "gateway", big, 1); err != nil || len(vs) != 0 {
		t.Errorf("Versions before 2^40: %v, %v", vs, err)
	}
	if es, err := s.Audit(ctx, big, 1); err != nil || len(es) != 0 {
		t.Errorf("Audit before 2^40: %v, %v", es, err)
	}
	for _, v := range []int64{0, -1, big} { // 0 is what an empty JSON body gives
		if _, err := s.Activate(ctx, "alice", "gateway", v, 0); !errors.Is(err, ErrNotFound) {
			t.Errorf("Activate(%d) = %v, want ErrNotFound", v, err)
		}
	}
	for name, bad := range map[string]string{"NUL": "a\x00b", "invalid UTF-8": "a\xff"} {
		_, _, err1 := s.CreateVersion(ctx, "alice", "gateway", bad, "")
		_, _, err2 := s.CreateVersion(ctx, "alice", "gateway", "a: 1", bad)
		_, err3 := s.Keys(ctx, bad, 1)
		_, err4 := s.AddKey(ctx, "alice", bad, "acme", strings.Repeat("a", 64))
		err5 := s.RevokeKey(ctx, "alice", bad)
		for i, err := range []error{err1, err2, err3, err4, err5} {
			if !errors.Is(err, ErrInvalid) {
				t.Errorf("%s, call %d: %v, want ErrInvalid", name, i+1, err)
			}
		}
	}
	if _, _, err := s.CreateVersion(ctx, "alice", "nope", "a: 1", ""); err == nil {
		t.Error("stored an unknown kind")
	}
	if _, err := s.AddKey(ctx, "alice", "k", "acme", "PLAINTEXTKEY"); err == nil {
		t.Error("stored something that is not a hash")
	}
}

func TestKeysInByteOrder(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	for i, id := range []string{"b", "B", "a", "_"} {
		if _, err := s.AddKey(ctx, "alice", id, "acme", strings.Repeat(string("0123"[i]), 64)); err != nil {
			t.Fatal(err)
		}
	}
	ks, err := s.Keys(ctx, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	got := ""
	for _, k := range ks {
		got += k.ID
	}
	if got != "B_ab" {
		t.Errorf("order = %q, want B_ab whatever the database's locale", got)
	}
}

// A client that vanishes mid-write must not hold the write lock for long.
func TestServerSideTimeouts(t *testing.T) {
	s := newStore(t)
	for _, name := range []string{"statement_timeout", "idle_in_transaction_session_timeout"} {
		var v string
		if err := s.pool.QueryRow(context.Background(), "SELECT current_setting($1)", name).Scan(&v); err != nil || v != "5s" {
			t.Errorf("%s = %q, %v; want 5s", name, v, err)
		}
	}
}

func TestStrictIsolationDefault(t *testing.T) {
	u := newURL(t) + "&default_transaction_isolation=repeatable%20read"
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			s, err := Open(context.Background(), u)
			if err != nil {
				t.Error(err)
				return
			}
			defer s.Close()
			for i := range 5 {
				if _, _, err := s.CreateVersion(context.Background(), "alice", "gateway", fmt.Sprintf("a: %d", i), ""); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
}

func TestMissingStateRow(t *testing.T) {
	s := newStore(t)
	exec(t, s, "DELETE FROM state")
	if _, _, err := s.CreateVersion(context.Background(), "alice", "gateway", "a: 1", ""); err == nil {
		t.Error("wrote without taking the lock")
	}
}

// silentProxy forwards to the Postgres in rawURL until silent is set, or until
// a client sends trigger. From then on it swallows everything, as a firewall may.
func silentProxy(t *testing.T, rawURL, trigger string) (proxied string, silent *atomic.Bool, hangUp func()) {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	server := u.Host
	silent = new(atomic.Bool)
	conns := make(chan net.Conn, 100)
	pipe := func(dst, src net.Conn, trigger string) {
		buf := make([]byte, 32<<10)
		for {
			n, err := src.Read(buf)
			if err != nil {
				_ = dst.Close()
				return
			}
			if trigger != "" && strings.Contains(string(buf[:n]), trigger) {
				silent.Store(true)
			}
			if !silent.Load() {
				_, _ = dst.Write(buf[:n])
			}
		}
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			b, err := net.Dial("tcp", server)
			if err != nil {
				_ = c.Close()
				continue
			}
			conns <- c
			go pipe(b, c, trigger)
			go pipe(c, b, "")
		}
	}()
	u.Host = ln.Addr().String()
	return u.String(), silent, func() {
		for len(conns) > 0 {
			_ = (<-conns).Close()
		}
	}
}

// Stopping while Postgres is silent during a migration must be quick too.
func TestOpenCanceledWhileSilent(t *testing.T) {
	proxied, silent, hangUp := silentProxy(t, newURL(t), "pg_advisory_xact_lock")
	t.Cleanup(hangUp)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		s, err := Open(ctx, proxied)
		if err == nil {
			s.Close()
		}
		done <- err
	}()
	for deadline := time.Now().Add(5 * time.Second); !silent.Load(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the migration never started")
		}
	}
	begin := time.Now()
	cancel()
	if err := <-done; err == nil || time.Since(begin) > 3*time.Second {
		t.Errorf("Open: err %v, %v after the cancel; want a quick failure", err, time.Since(begin))
	}
}

// A connection that goes silent, as when a firewall drops it, must not hang a
// request: the server's own timeouts can't reach us.
func TestSilentConnection(t *testing.T) {
	proxied, silent, hangUp := silentProxy(t, newURL(t), "")
	s, err := Open(context.Background(), proxied)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	t.Cleanup(hangUp) // let the pool finish closing
	addVersion(t, s, "gateway", "a: 1")
	s.timeout = 300 * time.Millisecond
	silent.Store(true)
	for name, call := range map[string]func() error{
		"Ping":     func() error { return s.Ping(context.Background()) },
		"Versions": func() error { _, err := s.Versions(context.Background(), "gateway", 0, 1); return err },
		"Body":     func() error { _, err := s.Body(context.Background(), "gateway", 1); return err },
		"Keys":     func() error { _, err := s.Keys(context.Background(), "", 1); return err },
		"Audit":    func() error { _, err := s.Audit(context.Background(), 0, 1); return err },
		"write":    func() error { return s.RevokeKey(context.Background(), "alice", "k") },
	} {
		begin := time.Now()
		if err := call(); err == nil || time.Since(begin) > 3*time.Second {
			t.Errorf("%s: err %v after %v, want a quick failure", name, err, time.Since(begin))
		}
	}
	silent.Store(false)
	if err := s.Ping(context.Background()); err != nil {
		t.Errorf("no recovery once the connection works again: %v", err)
	}

	silent.Store(true)
	begin := time.Now()
	s.Close()
	if took := time.Since(begin); took > 3*time.Second {
		t.Errorf("Close took %v: with the 10s drain, shutdown would pass Compose's 15s kill", took)
	}
}
