package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"time"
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
}

func migrate(ctx context.Context, db *sql.DB, now time.Time) error {
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL)`); err != nil {
		return err
	}
	var have int
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&have); err != nil {
		return err
	}
	if have > len(migrations) {
		return fmt.Errorf("the file has schema version %d and this release knows %d", have, len(migrations))
	}
	for v := have + 1; v <= len(migrations); v++ {
		tx, err := db.BeginTx(ctx, nil)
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
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, v, micro(now)); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}
