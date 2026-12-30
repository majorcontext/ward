package sqlite

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.majorcontext.com/ward/internal/land"
	"go.majorcontext.com/ward/internal/mirror"
)

// A file that an earlier release made has the tables and no schema_migrations. Open must keep its rows and bring it to the
// current version; a failure leaves a production state file unusable.
func TestOpenMigratesAFileOfTheEarlierRelease(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		mirrorSchema + checkSchema + landSchema + userTokenSchema,
		`INSERT INTO lands (id, repo, ref, ended, body) VALUES ('l1', 'r', 'main', 1, '{"id":"l1","repo":"r","ref":"main","state":"landed"}')`,
		`INSERT INTO check_requests (rowid, id, repo, tree, commit_sha, check_json, check_hash, env, open) VALUES (7, 'c1', 'r', 't', 'x', '{}', 'h', 'e', 0)`,
		`INSERT INTO mirrors (name) VALUES ('m')`,
		`INSERT INTO seeds (mirror, state) VALUES ('m', 'started')`,
		`INSERT INTO check_results (request_id, repo, tree, check_hash, env, status, summary, log_url) VALUES ('c1', 'r', 't', 'h', 'e', 'pass', '', '')`,
	} {
		if _, err := old.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	_ = old.Close()

	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	blocked := path + ".v0"
	if err := os.MkdirAll(filepath.Join(blocked, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(t.Context(), path); err == nil || !strings.Contains(err.Error(), "copy the file before migration 1") {
		t.Fatalf("open with no copy = %v, want a refusal", err)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("a failed backup changed the database: %d bytes before, %d after, error %v", len(before), len(after), err)
	}
	if left, _ := filepath.Glob(path + ".v0.*"); len(left) != 0 {
		t.Errorf("a failed copy leaves %q", left)
	}
	if err := errors.Join(os.RemoveAll(blocked), os.Chmod(path, 0o600)); err != nil {
		t.Fatal(err)
	}

	now := time.Unix(1000, 0)
	s, err := Open(t.Context(), path, WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	var versions int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&versions); err != nil || versions != len(migrations) {
		t.Fatalf("versions = %d (%v), want %d", versions, err, len(migrations))
	}
	if state, applied, rowid, columns := rawState(t, path+".v0"); state != "landed" || applied != 0 || rowid != 7 || columns != 0 {
		t.Errorf("copy: land %q, %d migrations, rowid %d, %d columns ended_at, want the file from before the first migration", state, applied, rowid, columns)
	}
	if info, err := os.Stat(path + ".v0"); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("copy: %v, %v, want the mode of the file", info, err)
	}
	if l, ok, err := s.Land(t.Context(), "l1"); err != nil || !ok || l.State != land.Landed {
		t.Fatalf("land = %+v, %v, %v", l, ok, err)
	}
	if got, err := s.Results(t.Context(), "r", "t", "h", "e", ""); err != nil || len(got) != 1 || got[0].Status != "pass" {
		t.Fatalf("result of the tree key = %+v, %v: a pass from before the upgrade must stay valid", got, err)
	}
	if ok, err := s.HasMirror(t.Context(), "m"); err != nil || !ok {
		t.Fatalf("mirror = %v, %v", ok, err)
	}
	if st, err := s.Seed(t.Context(), "m"); err != nil || st != "started" {
		t.Fatalf("seed = %q, %v", st, err)
	}
	if ws, err := s.Wants(t.Context()); err != nil || len(ws) != 0 {
		t.Fatalf("wants = %+v, %v: an upgraded file starts with none", ws, err)
	}
	if n, err := s.Prune(t.Context(), now); err != nil || n != 0 {
		t.Fatalf("prune at the upgrade = %d, %v: rows that predate the upgrade must outlive one retention period", n, err)
	}
	if n, err := s.Prune(t.Context(), now.Add(time.Second)); err != nil || n != 1 {
		t.Fatalf("prune after the upgrade = %d, %v, want the ended land; the newest request stays", n, err)
	}
}

func rawState(t *testing.T, path string) (state string, applied, rowid, columns int) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if err := db.QueryRow(`SELECT json_extract(body, '$.state'), (SELECT COUNT(*) FROM sqlite_master WHERE name = 'schema_migrations'), (SELECT rowid FROM check_requests),
		(SELECT COUNT(*) FROM pragma_table_info('lands') WHERE name = 'ended_at') FROM lands`).Scan(&state, &applied, &rowid, &columns); err != nil {
		t.Fatal(err)
	}
	return state, applied, rowid, columns
}

func TestOpenKeepsCommittedRowsInTheLog(t *testing.T) {
	t.Parallel()
	src := filepath.Join(t.TempDir(), "source")
	db, err := sql.Open("sqlite", src)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; CREATE TABLE marker (n INTEGER); PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	read := func(name string) []byte {
		t.Helper()
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	main := read(src)
	if _, err := db.Exec(`INSERT INTO marker VALUES (17)`); err != nil {
		t.Fatal(err)
	}
	wal := read(src + "-wal")
	if len(wal) == 0 || !bytes.Equal(main, read(src)) {
		t.Fatal("want a row only in the log")
	}
	for _, shm := range []bool{true, false} {
		path := filepath.Join(t.TempDir(), "state.db")
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if suffix == "-shm" && !shm {
				continue
			}
			if err := os.WriteFile(path+suffix, read(src+suffix), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := beforeMigration(t.Context(), path, len(migrations)); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(read(path+"-wal"), wal) {
			t.Fatalf("read-only close changed the log with shm=%v", shm)
		}
		s, err := Open(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		backup, err := sql.Open("sqlite", "file:"+path+".v0?mode=ro")
		if err != nil {
			t.Fatal(err)
		}
		for name, conn := range map[string]*sql.DB{"store": s.db, "backup": backup} {
			var n int
			if err := conn.QueryRow(`SELECT n FROM marker`).Scan(&n); err != nil || n != 17 {
				t.Errorf("%s with shm=%v: row %d, error %v", name, shm, n, err)
			}
		}
		if err := errors.Join(s.Close(), backup.Close()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOpenKeepsNoCopyWithoutAMigrationOfAFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for range 2 {
		s, err := Open(t.Context(), filepath.Join(dir, "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		for _, suffix := range []string{"-wal", "-shm"} {
			if _, err := os.Stat(filepath.Join(dir, "state.db"+suffix)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("after close %s: %v", suffix, err)
			}
		}
	}
	if files, err := filepath.Glob(filepath.Join(dir, "*.v*")); err != nil || len(files) != 0 {
		t.Errorf("copies = %q, %v, want none", files, err)
	}
}

// A production container has a read-only root and no writable temp directory, and a migration of a file with rows needs a
// statement journal. Open must keep temporary files in memory, so it never asks the system for a temp path.
func TestOpenKeepsTemporaryFilesInMemory(t *testing.T) {
	t.Parallel()
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	var store int
	if err := s.db.QueryRow(`PRAGMA temp_store`).Scan(&store); err != nil || store != 2 {
		t.Fatalf("temp_store = %d, %v; want 2 (memory)", store, err)
	}
}

func TestPollingStateMigratesForwardAndAnEarlierReleaseRefusesIt(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.db")
	// earlier opens the file as the release before the migration does.
	earlier := func(then string) error {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		if err := migrateTo(t.Context(), db, path, time.Unix(500, 0), migrations[:sinceMigration-1]); err != nil {
			return err
		}
		_, err = db.Exec(then)
		return err
	}
	if err := earlier(`INSERT INTO service (id, subscription_id, events_cursor) VALUES (1, 'sub', 'c');
		INSERT INTO wants (scope, kind, version) VALUES ('m', 'reconcile', 3)`); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000, 0)
	s, err := Open(t.Context(), path, WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	if svc, err := s.Service(t.Context()); err != nil || svc.SubscriptionID != "sub" || svc.EventsCursor != "c" || svc.Events != mirror.EventsSubscription {
		t.Errorf("service = %+v, %v", svc, err)
	}
	if ws, err := s.Wants(t.Context()); err != nil || len(ws) != 1 || !ws[0].Since.Equal(now) {
		t.Errorf("wants = %+v, %v; want the time of the migration", ws, err)
	}
	_ = s.Close()
	if err := earlier(""); err == nil || err.Error() != fmt.Sprintf("the file has schema version %d and this release knows 11", len(migrations)) {
		t.Errorf("the earlier release opens the file = %v, want a refusal", err)
	}
	if err := errors.Join(os.Rename(path+".v11", path), earlier("")); err != nil {
		t.Errorf("the earlier release opens the copy = %v", err)
	}
}
