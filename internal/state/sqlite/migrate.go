package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"modernc.org/sqlite"
)

const mirrorSchema = `
CREATE TABLE IF NOT EXISTS service (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	subscription_id TEXT NOT NULL,
	events_cursor TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS partitions (partition INTEGER PRIMARY KEY, last_seq INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS mirrors (name TEXT PRIMARY KEY);
CREATE TABLE IF NOT EXISTS seeds (mirror TEXT PRIMARY KEY, state TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS seed_refs (mirror TEXT NOT NULL, ref TEXT NOT NULL, commit_sha TEXT NOT NULL, next TEXT NOT NULL, PRIMARY KEY (mirror, ref));
CREATE TABLE IF NOT EXISTS seed_cleanups (mirror TEXT PRIMARY KEY);
CREATE TABLE IF NOT EXISTS refs (
	mirror TEXT NOT NULL,
	ref TEXT NOT NULL,
	last_partition INTEGER NOT NULL DEFAULT -1,
	last_seq INTEGER NOT NULL DEFAULT 0,
	dirty INTEGER NOT NULL DEFAULT 0,
	version INTEGER NOT NULL DEFAULT 0,
	dirty_since INTEGER NOT NULL DEFAULT 0,
	pushed TEXT,
	attempts INTEGER NOT NULL DEFAULT 0,
	next_attempt INTEGER NOT NULL DEFAULT 0,
	failure TEXT NOT NULL DEFAULT '',
	message TEXT NOT NULL DEFAULT '',
	failure_since INTEGER NOT NULL DEFAULT 0,
	pushed_at INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (mirror, ref)
);`

// migrations is the history of the schema. A migration never changes after release: a change is a new entry. The first
// entry creates every table with IF NOT EXISTS, so a file that an earlier release made without schema_migrations
// takes it as its baseline.
var migrations = []string{
	mirrorSchema + checkSchema + landSchema + userTokenSchema + `
CREATE INDEX IF NOT EXISTS check_requests_open ON check_requests (open);`,
	`ALTER TABLE lands ADD COLUMN ended_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE check_requests ADD COLUMN closed_at INTEGER NOT NULL DEFAULT 0;`,
	`ALTER TABLE check_requests ADD COLUMN base TEXT NOT NULL DEFAULT '';
ALTER TABLE check_requests ADD COLUMN base_tree TEXT NOT NULL DEFAULT '';`,
	`ALTER TABLE check_requests ADD COLUMN key_base TEXT NOT NULL DEFAULT '';
ALTER TABLE check_results ADD COLUMN key_base TEXT NOT NULL DEFAULT '';
CREATE INDEX check_requests_key_base ON check_requests (repo, tree, check_hash, env, key_base, open);
CREATE INDEX check_results_key_base ON check_results (repo, tree, check_hash, env, key_base);
DROP INDEX check_requests_key;
DROP INDEX check_results_key;`,
	`CREATE TABLE wants (
	scope TEXT NOT NULL,
	kind TEXT NOT NULL,
	version INTEGER NOT NULL DEFAULT 0,
	attempts INTEGER NOT NULL DEFAULT 0,
	next_at INTEGER NOT NULL DEFAULT 0,
	message TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (scope, kind)
);
CREATE TABLE want_versions (scope TEXT PRIMARY KEY, last INTEGER NOT NULL);
ALTER TABLE service ADD COLUMN reset_epoch INTEGER NOT NULL DEFAULT 0;
ALTER TABLE mirrors ADD COLUMN reset_epoch INTEGER NOT NULL DEFAULT 0;`,
	`ALTER TABLE wants ADD COLUMN tag INTEGER NOT NULL DEFAULT 0;`,
	`ALTER TABLE check_requests ADD COLUMN run_tree TEXT NOT NULL DEFAULT '';`,
	`CREATE INDEX check_requests_run_tree ON check_requests (repo, run_tree);`,
	`CREATE TABLE keys (
	kid TEXT PRIMARY KEY,
	principal TEXT NOT NULL,
	public_key BLOB NOT NULL,
	class TEXT NOT NULL,
	scopes TEXT NOT NULL,
	repos TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	revoked_at INTEGER NOT NULL DEFAULT 0
);`,
	`CREATE TABLE audit (
	id TEXT PRIMARY KEY,
	at INTEGER NOT NULL,
	route TEXT NOT NULL,
	repo TEXT NOT NULL,
	ref TEXT NOT NULL,
	result TEXT NOT NULL,
	principal TEXT NOT NULL,
	device TEXT NOT NULL,
	agent TEXT NOT NULL,
	label TEXT NOT NULL,
	class TEXT NOT NULL,
	request_id TEXT NOT NULL
) WITHOUT ROWID;
CREATE INDEX audit_at ON audit (at DESC, id DESC);`,
	`CREATE TABLE passed_lands (id TEXT PRIMARY KEY, body TEXT NOT NULL, created_at INTEGER NOT NULL) WITHOUT ROWID;`,
	`CREATE TABLE event_reads (repo TEXT PRIMARY KEY, cursor TEXT NOT NULL);
ALTER TABLE service ADD COLUMN events_mode TEXT NOT NULL DEFAULT 'subscription';
ALTER TABLE wants ADD COLUMN since INTEGER NOT NULL DEFAULT 0;`,
	`CREATE INDEX lands_owner ON lands (body ->> '$.owner') WHERE ended = 0;`,
	`ALTER TABLE lands ADD COLUMN canceled INTEGER NOT NULL DEFAULT 0;`,
}

// sinceMigration is the migration whose rows of wants take the time of the migration, because nobody stored their time.
const sinceMigration = 12

func migrate(ctx context.Context, db *sql.DB, path string, now time.Time) error {
	return migrateTo(ctx, db, path, now, migrations)
}

// The first use of the writable connection can change the file header to WAL mode.
func beforeMigration(ctx context.Context, path string, latest int) (int, error) {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	} else if err != nil {
		return 0, err
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)&_pragma=temp_store(MEMORY)")
	if err != nil {
		return 0, err
	}
	defer func() { _ = db.Close() }()
	var tables, history, have int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(*) FILTER (WHERE name = 'schema_migrations' COLLATE NOCASE) FROM sqlite_master`).Scan(&tables, &history); err != nil {
		return 0, err
	}
	if history != 0 {
		if err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&have); err != nil {
			return 0, err
		}
	}
	if have > latest {
		return 0, fmt.Errorf("the file has schema version %d and this release knows %d", have, latest)
	}
	if tables > 0 && have < latest {
		if err := keepCopy(ctx, db, path, have); err != nil {
			return 0, fmt.Errorf("copy the file before migration %d: %w", have+1, err)
		}
	}
	return have, nil
}

func migrateTo(ctx context.Context, db *sql.DB, path string, now time.Time, migrations []string) error {
	have, err := beforeMigration(ctx, path, len(migrations))
	if err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL)`); err != nil {
		return err
	}
	for v := have + 1; v <= len(migrations); v++ {
		tx, err := begin(ctx, db)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, migrations[v-1]); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("migration %d: %w", v, err)
		}
		if v == 2 {
			for _, q := range []string{
				`UPDATE lands SET ended_at = ? WHERE ended = 1`,
				`UPDATE check_requests SET closed_at = ? WHERE open = 0`,
			} {
				if _, err := tx.ExecContext(ctx, q, micro(now)); err != nil {
					_ = tx.Rollback()
					return fmt.Errorf("migration %d: %w", v, err)
				}
			}
		}
		if v == sinceMigration {
			if _, err := tx.ExecContext(ctx, `UPDATE wants SET since = ?`, micro(now)); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("migration %d: %w", v, err)
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, v, micro(now)); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := commit(ctx, tx); err != nil {
			return err
		}
	}
	return nil
}

// keepCopy writes the file as it is at the schema version to path.vN, because an earlier release refuses a migrated file.
// It replaces an older copy of the version: a file is at a version again only after somebody restored it. It copies pages
// and not rows, because VACUUM INTO can change a rowid, and a rowid is the sequence number of a check request.
func keepCopy(ctx context.Context, db *sql.DB, path string, version int) error {
	dst := fmt.Sprintf("%s.v%d", path, version)
	tmp := dst + ".tmp"
	for _, left := range []string{tmp, tmp + "-journal"} {
		if err := os.Remove(left); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp) }()
	if err := errors.Join(f.Chmod(info.Mode().Perm()), f.Close()); err != nil {
		return err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if err := conn.Raw(func(c any) error {
		b, err := c.(interface {
			NewBackup(uri string) (*sqlite.Backup, error)
		}).NewBackup("file:" + tmp)
		if err != nil {
			return err
		}
		more, err := b.Step(-1)
		if err == nil && more {
			err = errors.New("sqlite: the backup did not copy every page")
		}
		return errors.Join(err, b.Finish())
	}); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(dst))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}
