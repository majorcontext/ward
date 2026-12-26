package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"go.majorcontext.com/ward/internal/mirror"
)

func (s *Store) Wants(ctx context.Context) ([]mirror.Want, error) {
	rows, err := s.q.QueryContext(ctx, `SELECT scope, kind, version, attempts, next_at, message, tag, since FROM wants ORDER BY scope, kind`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []mirror.Want
	for rows.Next() {
		var w mirror.Want
		var next, since int64
		if err := rows.Scan(&w.Scope, &w.Kind, &w.Version, &w.Attempts, &next, &w.Message, &w.Tag, &since); err != nil {
			return nil, err
		}
		w.NextAt, w.Since = fromMicro(next), fromMicro(since)
		out = append(out, w)
	}
	return out, rows.Err()
}

func requestWant(ctx context.Context, tx stmtTx, scope, kind, message string, tag int64, now time.Time) error {
	var version int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO want_versions (scope, last) VALUES (?, 1) ON CONFLICT (scope) DO UPDATE SET last = last + 1 RETURNING last`, scope).Scan(&version); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO wants (scope, kind, version, message, tag, since) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (scope, kind) DO UPDATE SET version = excluded.version, attempts = 0, next_at = 0, message = excluded.message, tag = excluded.tag,
			since = CASE WHEN since = 0 THEN excluded.since ELSE since END`, scope, kind, version, message, tag, micro(now))
	return err
}

func clearWant(ctx context.Context, tx stmtTx, scope, kind string, version int64) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM wants WHERE scope = ? AND kind = ? AND version = ?`, scope, kind, version)
	return err
}

func (s *Store) RequestWant(ctx context.Context, scope, kind, message string, tag int64, now time.Time) error {
	return s.tx(ctx, func(tx stmtTx) error { return requestWant(ctx, tx, scope, kind, message, tag, now) })
}

func (s *Store) DeferWant(ctx context.Context, scope, kind string, version int64, attempts int, next time.Time) error {
	if version == 0 {
		return s.exec(ctx, `INSERT INTO wants (scope, kind, attempts, next_at) VALUES (?, ?, ?, ?)
			ON CONFLICT (scope, kind) DO UPDATE SET attempts = excluded.attempts, next_at = excluded.next_at WHERE version = 0`, scope, kind, attempts, micro(next))
	}
	return s.exec(ctx, `UPDATE wants SET attempts = ?, next_at = ? WHERE scope = ? AND kind = ? AND version = ?`, attempts, micro(next), scope, kind, version)
}

func (s *Store) ClearWant(ctx context.Context, scope, kind string, version int64) error {
	return s.tx(ctx, func(tx stmtTx) error { return clearWant(ctx, tx, scope, kind, version) })
}

func requestReconciles(ctx context.Context, tx stmtTx, mirrors []string, now time.Time) error {
	for _, m := range mirrors {
		if err := requestWant(ctx, tx, m, mirror.WantReconcile, "", 0, now); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) FinishReset(ctx context.Context, id, cursor string, version int64, mirrors []string, now time.Time) error {
	return s.tx(ctx, func(tx stmtTx) error {
		if err := setSubscription(ctx, tx, id, cursor, true); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE service SET events_mode = ?`, string(mirror.EventsSubscription)); err != nil {
			return err
		}
		if err := requestReconciles(ctx, tx, mirrors, now); err != nil {
			return err
		}
		return clearWant(ctx, tx, mirror.ServiceScope, mirror.WantReset, version)
	})
}

func (s *Store) StartPolling(ctx context.Context, mirrors []string, now time.Time) error {
	return s.tx(ctx, func(tx stmtTx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO service (id, subscription_id, events_cursor, events_mode) VALUES (1, '', '', ?)
			ON CONFLICT (id) DO UPDATE SET events_mode = excluded.events_mode`, string(mirror.EventsPoll)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM event_reads`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM wants WHERE scope = ? AND kind IN (?, ?)`, mirror.ServiceScope, mirror.WantCatchUp, mirror.WantReset); err != nil {
			return err
		}
		return requestReconciles(ctx, tx, mirrors, now)
	})
}

func (s *Store) ResetReads(ctx context.Context, version int64) error {
	return s.tx(ctx, func(tx stmtTx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM event_reads`); err != nil {
			return err
		}
		return clearWant(ctx, tx, mirror.ServiceScope, mirror.WantReset, version)
	})
}

func (s *Store) ReadCursor(ctx context.Context, repo string) (string, error) {
	var cursor string
	err := s.q.QueryRowContext(ctx, `SELECT cursor FROM event_reads WHERE repo = ?`, repo).Scan(&cursor)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return cursor, err
}

func (s *Store) StartRead(ctx context.Context, repo, cursor string, mirrors []string, now time.Time) error {
	return s.tx(ctx, func(tx stmtTx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO event_reads (repo, cursor) VALUES (?, ?) ON CONFLICT (repo) DO UPDATE SET cursor = excluded.cursor`, repo, cursor); err != nil {
			return err
		}
		return requestReconciles(ctx, tx, mirrors, now)
	})
}

func (s *Store) RecordRead(ctx context.Context, repo, from, to string) (bool, error) {
	var n int64
	err := s.tx(ctx, func(tx stmtTx) error {
		res, err := tx.ExecContext(ctx, `UPDATE event_reads SET cursor = ? WHERE repo = ? AND cursor = ?`, to, repo, from)
		if err != nil {
			return err
		}
		n, err = res.RowsAffected()
		return err
	})
	return n == 1, err
}

func (s *Store) MirrorEpoch(ctx context.Context, name string) (int64, error) {
	var epoch int64
	err := s.q.QueryRowContext(ctx, `SELECT reset_epoch FROM mirrors WHERE name = ?`, name).Scan(&epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return epoch, err
}

func (s *Store) FinishSeed(ctx context.Context, name string, now time.Time) error {
	return s.tx(ctx, func(tx stmtTx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO seeds (mirror, state) VALUES (?, 'done') ON CONFLICT (mirror) DO UPDATE SET state = 'done'`, name); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM wants WHERE scope = ? AND kind = ?`, name, mirror.WantSeed); err != nil {
			return err
		}
		return requestWant(ctx, tx, name, mirror.WantReconcile, "", 0, now)
	})
}
