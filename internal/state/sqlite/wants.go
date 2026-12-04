package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/majorcontext/ward/internal/mirror"
)

func (s *Store) Wants(ctx context.Context) ([]mirror.Want, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT scope, kind, version, attempts, next_at, message, tag FROM wants ORDER BY scope, kind`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []mirror.Want
	for rows.Next() {
		var w mirror.Want
		var next int64
		if err := rows.Scan(&w.Scope, &w.Kind, &w.Version, &w.Attempts, &next, &w.Message, &w.Tag); err != nil {
			return nil, err
		}
		w.NextAt = fromMicro(next)
		out = append(out, w)
	}
	return out, rows.Err()
}

func requestWant(ctx context.Context, tx *sql.Tx, scope, kind, message string, tag int64) error {
	var version int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO want_versions (scope, last) VALUES (?, 1) ON CONFLICT (scope) DO UPDATE SET last = last + 1 RETURNING last`, scope).Scan(&version); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO wants (scope, kind, version, message, tag) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (scope, kind) DO UPDATE SET version = excluded.version, attempts = 0, next_at = 0, message = excluded.message, tag = excluded.tag`, scope, kind, version, message, tag)
	return err
}

func clearWant(ctx context.Context, tx *sql.Tx, scope, kind string, version int64) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM wants WHERE scope = ? AND kind = ? AND version = ?`, scope, kind, version)
	return err
}

func (s *Store) RequestWant(ctx context.Context, scope, kind, message string, tag int64) error {
	return s.tx(ctx, func(tx *sql.Tx) error { return requestWant(ctx, tx, scope, kind, message, tag) })
}

func (s *Store) DeferWant(ctx context.Context, scope, kind string, version int64, attempts int, next time.Time) error {
	if version == 0 {
		return s.exec(ctx, `INSERT INTO wants (scope, kind, attempts, next_at) VALUES (?, ?, ?, ?)
			ON CONFLICT (scope, kind) DO UPDATE SET attempts = excluded.attempts, next_at = excluded.next_at WHERE version = 0`, scope, kind, attempts, micro(next))
	}
	return s.exec(ctx, `UPDATE wants SET attempts = ?, next_at = ? WHERE scope = ? AND kind = ? AND version = ?`, attempts, micro(next), scope, kind, version)
}

func (s *Store) ClearWant(ctx context.Context, scope, kind string, version int64) error {
	return s.tx(ctx, func(tx *sql.Tx) error { return clearWant(ctx, tx, scope, kind, version) })
}

func (s *Store) FinishReset(ctx context.Context, id, cursor string, version int64) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if err := setSubscription(ctx, tx, id, cursor, true); err != nil {
			return err
		}
		return clearWant(ctx, tx, mirror.ServiceScope, mirror.WantReset, version)
	})
}

func (s *Store) MirrorEpoch(ctx context.Context, name string) (int64, error) {
	var epoch int64
	err := s.db.QueryRowContext(ctx, `SELECT reset_epoch FROM mirrors WHERE name = ?`, name).Scan(&epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return epoch, err
}

func (s *Store) FinishSeed(ctx context.Context, name string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO seeds (mirror, state) VALUES (?, 'done') ON CONFLICT (mirror) DO UPDATE SET state = 'done'`, name); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM wants WHERE scope = ? AND kind = ?`, name, mirror.WantSeed); err != nil {
			return err
		}
		return requestWant(ctx, tx, name, mirror.WantReconcile, "", 0)
	})
}
