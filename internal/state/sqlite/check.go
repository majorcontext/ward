package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"time"

	"go.majorcontext.com/ward/internal/check"
)

const checkSchema = `
CREATE TABLE IF NOT EXISTS check_requests (
	id TEXT PRIMARY KEY,
	repo TEXT NOT NULL,
	tree TEXT NOT NULL,
	commit_sha TEXT NOT NULL,
	check_json TEXT NOT NULL,
	check_hash TEXT NOT NULL,
	env TEXT NOT NULL,
	accepted_at INTEGER NOT NULL DEFAULT 0,
	open INTEGER NOT NULL DEFAULT 1
);
CREATE INDEX IF NOT EXISTS check_requests_key ON check_requests (repo, tree, check_hash, env, open);
CREATE TABLE IF NOT EXISTS check_results (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	request_id TEXT NOT NULL UNIQUE,
	repo TEXT NOT NULL,
	tree TEXT NOT NULL,
	check_hash TEXT NOT NULL,
	env TEXT NOT NULL,
	status TEXT NOT NULL,
	summary TEXT NOT NULL,
	log_url TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS check_results_key ON check_results (repo, tree, check_hash, env);
CREATE TABLE IF NOT EXISTS check_leases (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	lease_id TEXT NOT NULL UNIQUE,
	request_id TEXT NOT NULL,
	kid TEXT NOT NULL,
	until INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS check_leases_request ON check_leases (request_id, seq);`

var _ check.Store = (*Store)(nil)

const requestColumns = `id, repo, tree, commit_sha, check_json, check_hash, env, accepted_at, open, base, base_tree, key_base, run_tree`

type scanner interface{ Scan(...any) error }

func scanRequest(row scanner) (check.Request, error) {
	var r check.Request
	var raw, runTree string
	var accepted int64
	if err := row.Scan(&r.ID, &r.Repo, &r.Tree, &r.Commit, &raw, &r.Hash, &r.Env, &accepted, &r.Open, &r.Base, &r.BaseTree, &r.KeyBase, &runTree); err != nil {
		return check.Request{}, err
	}
	if runTree != "" {
		r.KeyTree, r.Tree = r.Tree, runTree
	}
	r.AcceptedAt = fromMicro(accepted)
	return r, json.Unmarshal([]byte(raw), &r.Check)
}

func insertRequest(ctx context.Context, tx stmtTx, r check.Request) error {
	raw, err := json.Marshal(r.Check)
	if err != nil {
		return err
	}
	runTree := ""
	if key := r.Key().Tree; key != r.Tree {
		runTree = r.Tree
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO check_requests (`+requestColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?)`,
		r.ID, r.Repo, r.Key().Tree, r.Commit, string(raw), r.Hash, r.Env, micro(r.AcceptedAt), r.Base, r.BaseTree, r.KeyBase, runTree)
	return err
}

func (s *Store) OpenRequest(ctx context.Context, r check.Request) (check.Request, bool, error) {
	out, created := r, false
	err := s.tx(ctx, func(tx stmtTx) error {
		cur, err := scanRequest(tx.QueryRowContext(ctx, `SELECT `+requestColumns+` FROM check_requests
			WHERE repo = ? AND tree = ? AND check_hash = ? AND env = ? AND key_base = ? AND open = 1 ORDER BY rowid LIMIT 1`, r.Repo, r.Key().Tree, r.Hash, r.Env, r.KeyBase))
		if err == nil {
			out = cur
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var passed int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM check_results WHERE repo = ? AND tree = ? AND check_hash = ? AND env = ? AND key_base = ? AND status = 'pass'`,
			r.Repo, r.Key().Tree, r.Hash, r.Env, r.KeyBase).Scan(&passed); err != nil || passed > 0 {
			return err
		}
		if r.FailedAfter != nil {
			var failed int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM check_results WHERE repo = ? AND tree = ? AND check_hash = ? AND env = ? AND key_base = ? AND status != 'pass' AND id > ?`,
				r.Repo, r.Key().Tree, r.Hash, r.Env, r.KeyBase, *r.FailedAfter).Scan(&failed); err != nil || failed > 0 {
				return err
			}
		}
		if err := insertRequest(ctx, tx, r); err != nil {
			return err
		}
		created = true
		return nil
	})
	return out, created && err == nil, err
}

func (s *Store) Request(ctx context.Context, id string) (check.Request, bool, error) {
	r, err := scanRequest(s.q.QueryRowContext(ctx, `SELECT `+requestColumns+` FROM check_requests WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return check.Request{}, false, nil
	}
	return r, err == nil, err
}

func (s *Store) OpenRequests(ctx context.Context) ([]check.Request, error) {
	rows, err := s.q.QueryContext(ctx, `SELECT `+requestColumns+` FROM check_requests WHERE open = 1 ORDER BY rowid`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []check.Request
	for rows.Next() {
		r, err := scanRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) Supersede(ctx context.Context, old string, seen time.Time, next check.Request, now time.Time) (bool, error) {
	done := false
	err := s.tx(ctx, func(tx stmtTx) error {
		var open, passed int
		var accepted int64
		var key check.Key
		err := tx.QueryRowContext(ctx, `SELECT open, accepted_at, repo, tree, check_hash, env, key_base, (SELECT COUNT(*) FROM check_results WHERE repo = r.repo AND tree = r.tree AND check_hash = r.check_hash AND env = r.env AND key_base = r.key_base AND status = 'pass')
			FROM check_requests r WHERE id = ?`, old).Scan(&open, &accepted, &key.Repo, &key.Tree, &key.Hash, &key.Env, &key.KeyBase, &passed)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if key != next.Key() {
			return check.ErrKeyMismatch
		}
		if open == 0 || accepted != micro(seen) || passed > 0 {
			return nil
		}
		var until int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(until), 0) FROM check_leases WHERE request_id = ? AND until > ?`, old, micro(now)).Scan(&until); err != nil {
			return err
		}
		if until > 0 {
			return &check.LeasedError{Until: fromMicro(until)}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE check_requests SET open = 0, closed_at = ? WHERE id = ?`, micro(now), old); err != nil {
			return err
		}
		if err := insertRequest(ctx, tx, next); err != nil {
			return err
		}
		done = true
		return nil
	})
	return done && err == nil, err
}

func (s *Store) AddResult(ctx context.Context, r check.Result) (bool, error) {
	added := false
	err := s.tx(ctx, func(tx stmtTx) error {
		var key check.Key
		err := tx.QueryRowContext(ctx, `SELECT repo, tree, check_hash, env, key_base FROM check_requests WHERE id = ?`, r.RequestID).Scan(&key.Repo, &key.Tree, &key.Hash, &key.Env, &key.KeyBase)
		if err == nil && key != r.Key() {
			return check.ErrKeyMismatch
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO check_results (request_id, repo, tree, check_hash, env, key_base, status, summary, log_url)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (request_id) DO NOTHING`,
			r.RequestID, r.Repo, r.Tree, r.Hash, r.Env, r.KeyBase, string(r.Status), r.Summary, r.LogURL)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		added = true
		if _, err := tx.ExecContext(ctx, `UPDATE check_requests SET open = 0, closed_at = ? WHERE id = ?`, micro(s.now()), r.RequestID); err != nil {
			return err
		}
		if r.Status == check.StatusPass {
			_, err = tx.ExecContext(ctx, `UPDATE check_requests SET open = 0, closed_at = ? WHERE open = 1 AND repo = ? AND tree = ? AND check_hash = ? AND env = ? AND key_base = ?`, micro(s.now()), r.Repo, r.Tree, r.Hash, r.Env, r.KeyBase)
		}
		return err
	})
	return added, err
}

func (s *Store) Results(ctx context.Context, repo, tree, hash, env, keyBase string) ([]check.Result, error) {
	rows, err := s.q.QueryContext(ctx, `SELECT id, request_id, status, summary, log_url FROM check_results
		WHERE repo = ? AND tree = ? AND check_hash = ? AND env = ? AND key_base = ? ORDER BY id`, repo, tree, hash, env, keyBase)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []check.Result
	for rows.Next() {
		r := check.Result{Repo: repo, Tree: tree, Hash: hash, Env: env, KeyBase: keyBase}
		var status string
		if err := rows.Scan(&r.ID, &r.RequestID, &status, &r.Summary, &r.LogURL); err != nil {
			return nil, err
		}
		r.Status = check.Status(status)
		out = append(out, r)
	}
	return out, rows.Err()
}

type framed struct {
	row       scanner
	pre, post []any
}

func (f framed) Scan(dest ...any) error {
	return f.row.Scan(append(append(append([]any{}, f.pre...), dest...), f.post...)...)
}

func (s *Store) Runs(ctx context.Context, f check.RunFilter, before int64, n int, now time.Time) ([]check.Run, error) {
	if before <= 0 {
		before = math.MaxInt64
	}
	trees, err := json.Marshal(f.Trees)
	if err != nil {
		return nil, err
	}
	ids, err := json.Marshal(f.IDs)
	if err != nil {
		return nil, err
	}
	cols := "r." + strings.ReplaceAll(requestColumns, ", ", ", r.")
	rows, err := s.q.QueryContext(ctx, `SELECT r.rowid, `+cols+`, r.closed_at,
		EXISTS (SELECT 1 FROM check_leases l WHERE l.request_id = r.id AND l.until > ?),
		COALESCE(res.id, 0), COALESCE(res.tree, ''), COALESCE(res.key_base, ''), COALESCE(res.status, ''), COALESCE(res.summary, ''), COALESCE(res.log_url, '')
		FROM check_requests r LEFT JOIN check_results res ON res.request_id = r.id
		WHERE r.rowid IN (SELECT rowid FROM check_requests WHERE repo = ? AND run_tree IN (SELECT value FROM json_each(?)) UNION ALL SELECT rowid FROM check_requests WHERE repo = ? AND tree IN (SELECT value FROM json_each(?)) AND +run_tree = ''
			UNION ALL SELECT rowid FROM check_requests WHERE +repo = ? AND id IN (SELECT value FROM json_each(?)))
		AND (? = '' OR r.base_tree = ?) AND r.rowid < ? ORDER BY r.rowid DESC LIMIT ?`,
		micro(now), f.Repo, string(trees), f.Repo, string(trees), f.Repo, string(ids), f.BaseTree, f.BaseTree, before, n)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []check.Run
	for rows.Next() {
		var run check.Run
		var closed int64
		var res check.Result
		var status string
		req, err := scanRequest(framed{rows, []any{&run.Seq}, []any{&closed, &run.Leased, &res.ID, &res.Tree, &res.KeyBase, &status, &res.Summary, &res.LogURL}})
		if err != nil {
			return nil, err
		}
		run.Request = req
		if closed != 0 {
			run.ClosedAt = fromMicro(closed)
		}
		if res.ID != 0 {
			res.RequestID, res.Repo, res.Hash, res.Env, res.Status = req.ID, req.Repo, req.Hash, req.Env, check.Status(status)
			run.Result = &res
		}
		out = append(out, run)
	}
	return out, rows.Err()
}

func (s *Store) MaxResultID(ctx context.Context) (int64, error) {
	var n int64
	err := s.q.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM check_results`).Scan(&n)
	return n, err
}

// leasable is one clause for Lease and Waiting, so the count never disagrees with what a runner gets. repos must not be empty.
func leasable(repos []string, now time.Time) (string, []any) {
	args := make([]any, 0, len(repos)+1)
	for _, r := range repos {
		args = append(args, r)
	}
	return ` FROM check_requests r WHERE open = 1 AND repo IN (?` + strings.Repeat(`, ?`, len(repos)-1) + `)
		AND NOT EXISTS (SELECT 1 FROM check_leases l WHERE l.request_id = r.id AND l.until > ?)`, append(args, micro(now))
}

func (s *Store) Waiting(ctx context.Context, repos []string, now time.Time) (int, error) {
	if len(repos) == 0 {
		return 0, nil
	}
	from, args := leasable(repos, now)
	var n int
	err := s.q.QueryRowContext(ctx, `SELECT COUNT(*)`+from, args...).Scan(&n)
	return n, err
}

func (s *Store) Lease(ctx context.Context, repos []string, kid, leaseID string, now, until time.Time) (check.Request, bool, error) {
	if len(repos) == 0 {
		return check.Request{}, false, nil
	}
	var out check.Request
	leased := false
	from, args := leasable(repos, now)
	err := s.tx(ctx, func(tx stmtTx) error {
		r, err := scanRequest(tx.QueryRowContext(ctx, `SELECT `+requestColumns+from+` ORDER BY rowid LIMIT 1`, args...))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO check_leases (lease_id, request_id, kid, until) VALUES (?, ?, ?, ?)`, leaseID, r.ID, kid, micro(until)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE check_requests SET accepted_at = ? WHERE id = ?`, micro(now), r.ID); err != nil {
			return err
		}
		r.AcceptedAt = now
		out, leased = r, true
		return nil
	})
	return out, leased, err
}

func (s *Store) RenewLease(ctx context.Context, leaseID, kid string, repos []string, until time.Time) (bool, error) {
	if len(repos) == 0 {
		return false, nil
	}
	args := []any{micro(until), leaseID, kid}
	for _, r := range repos {
		args = append(args, r)
	}
	res, err := s.q.ExecContext(ctx, `UPDATE check_leases SET until = ? WHERE lease_id = ? AND kid = ?
		AND EXISTS (SELECT 1 FROM check_requests r WHERE r.id = check_leases.request_id AND r.open = 1 AND r.repo IN (?`+strings.Repeat(`, ?`, len(repos)-1)+`))
		AND NOT EXISTS (SELECT 1 FROM check_leases n WHERE n.request_id = check_leases.request_id AND n.seq > check_leases.seq)`,
		args...)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func (s *Store) LeaseRepo(ctx context.Context, leaseID, kid string, repos []string, now time.Time) (string, bool, error) {
	if len(repos) == 0 {
		return "", false, nil
	}
	args := []any{leaseID, kid, micro(now)}
	for _, r := range repos {
		args = append(args, r)
	}
	var repo string
	err := s.q.QueryRowContext(ctx, `SELECT r.repo FROM check_leases l JOIN check_requests r ON r.id = l.request_id
		WHERE l.lease_id = ? AND l.kid = ? AND l.until > ? AND r.open = 1 AND r.repo IN (?`+strings.Repeat(`, ?`, len(repos)-1)+`)
		AND NOT EXISTS (SELECT 1 FROM check_leases n WHERE n.request_id = l.request_id AND n.seq > l.seq)`, args...).Scan(&repo)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return repo, err == nil, err
}

func (s *Store) Leased(ctx context.Context, requestID, kid string) (bool, error) {
	var n int
	err := s.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM check_leases WHERE request_id = ? AND kid = ?`, requestID, kid).Scan(&n)
	return n > 0, err
}
