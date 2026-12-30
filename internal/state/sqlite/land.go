package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"time"

	"go.majorcontext.com/motte/meta"

	"go.majorcontext.com/ward/internal/land"
)

const landSchema = `
CREATE TABLE IF NOT EXISTS lands (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	id TEXT NOT NULL UNIQUE,
	repo TEXT NOT NULL,
	ref TEXT NOT NULL,
	ended INTEGER NOT NULL DEFAULT 0,
	body TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS lands_queue ON lands (repo, ref, ended, seq);`

var _ land.Store = (*Store)(nil)

func decodeLand(row scanner) (land.Land, error) {
	var raw string
	if err := row.Scan(&raw); err != nil {
		return land.Land{}, err
	}
	var l land.Land
	err := json.Unmarshal([]byte(raw), &l)
	return l, err
}

// stoppedCode is the code of the end of a row of lands that is stopped, or the empty text.
const stoppedCode = `CASE
	WHEN ended = 1 OR body ->> '$.state' NOT IN ('queued', 'checking') THEN ''
	WHEN canceled = 1 THEN 'land_canceled'
	WHEN EXISTS (SELECT 1 FROM keys WHERE revoked_at > 0 AND kid IN (body ->> '$.actor.Device', body ->> '$.actor.Agent')) THEN 'key_revoked'
	ELSE '' END`

const selectLand = `SELECT body FROM lands WHERE id = ?`

func (s *Store) InsertLand(ctx context.Context, l land.Land, maxOpen int) error {
	raw, err := json.Marshal(l)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(tx stmtTx) error {
		if _, ok, err := decodePassed(tx.QueryRowContext(ctx, selectPassed, l.ID)); err != nil {
			return err
		} else if ok {
			return land.ErrIDInUse
		}
		if l.Owner != "" {
			var open, inRepo int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(repo = ?), 0) FROM lands WHERE ended = 0 AND body ->> '$.owner' = ?`, l.Repo, l.Owner).Scan(&open, &inRepo); err != nil {
				return err
			} else if inRepo >= maxOpen || open >= maxOpen*land.OwnerOpenFactor {
				return land.ErrTooManyOpen
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO lands (id, repo, ref, ended, body) VALUES (?, ?, ?, 0, ?)`, l.ID, l.Repo, l.Ref, string(raw))
		return err
	})
}

func (s *Store) Land(ctx context.Context, id string) (land.Land, bool, error) {
	var ended int64
	l, err := decodeLand(framed{s.q.QueryRowContext(ctx, `SELECT ended_at, body FROM lands WHERE id = ?`, id), []any{&ended}, nil})
	if errors.Is(err, sql.ErrNoRows) {
		return land.Land{}, false, nil
	}
	if ended != 0 {
		l.EndedAt = fromMicro(ended)
	}
	return l, err == nil, err
}

func (s *Store) NextLands(ctx context.Context, key land.Key, n int) ([]land.Land, error) {
	rows, err := s.q.QueryContext(ctx, `SELECT body FROM lands WHERE repo = ? AND ref = ? AND ended = 0 ORDER BY seq LIMIT ?`, key.Repo, key.Ref, n)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []land.Land
	for rows.Next() {
		l, err := decodeLand(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func (s *Store) LandsBefore(ctx context.Context, id string) (int, error) {
	var n int
	err := s.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM lands l JOIN lands o ON o.repo = l.repo AND o.ref = l.ref AND o.ended = 0 AND o.seq < l.seq WHERE l.id = ?`, id).Scan(&n)
	return n, err
}

func (s *Store) SaveLands(ctx context.Context, ls ...land.Land) error {
	if err := land.CheckBatch(ls); err != nil {
		return err
	}
	return s.tx(ctx, func(tx stmtTx) error {
		now := s.now()
		for _, l := range ls {
			var key land.Key
			var ended bool
			err := tx.QueryRowContext(ctx, `SELECT repo, ref, ended FROM lands WHERE id = ?`, l.ID).Scan(&key.Repo, &key.Ref, &ended)
			if err == nil && key != (land.Key{Repo: l.Repo, Ref: l.Ref}) {
				return land.ErrKeyChanged
			}
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			if l.State == land.Landing {
				var code string
				if err := tx.QueryRowContext(ctx, `SELECT `+stoppedCode+` FROM lands WHERE id = ?`, l.ID).Scan(&code); err != nil {
					return err
				} else if code != "" {
					return land.ErrStopped
				}
			}
			raw, err := json.Marshal(l)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE lands SET ended = ?, ended_at = CASE WHEN ended = 0 AND ? = 1 THEN ? ELSE ended_at END, body = ? WHERE id = ?`,
				l.State.Ended(), l.State.Ended(), micro(now), string(raw), l.ID); err != nil {
				return err
			}
			if l.State.Ended() && !ended {
				if err := insertAudit(ctx, tx, l.AuditEntry(now)); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (s *Store) CancelLand(ctx context.Context, id string, by meta.Actor) (land.Land, bool, error) {
	var l land.Land
	err := s.tx(ctx, func(tx stmtTx) error {
		var err error
		if l, err = decodeLand(tx.QueryRowContext(ctx, selectLand, id)); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE lands SET canceled = 1 WHERE id = ? AND ended = 0 AND canceled = 0`, id)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		return insertAudit(ctx, tx, land.CancelAudit(l, s.now(), by))
	})
	if errors.Is(err, sql.ErrNoRows) {
		return land.Land{}, false, nil
	}
	return l, err == nil, err
}

func (s *Store) StoppedLands(ctx context.Context, key land.Key) ([]land.Stopped, error) {
	rows, err := s.q.QueryContext(ctx, `SELECT body, code FROM (SELECT seq, body, `+stoppedCode+` AS code FROM lands WHERE repo = ? AND ref = ? AND ended = 0) WHERE code <> '' ORDER BY seq`, key.Repo, key.Ref)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []land.Stopped
	for rows.Next() {
		var raw string
		var st land.Stopped
		if err := rows.Scan(&raw, &st.Code); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &st.Land); err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

func (s *Store) LastEndedLand(ctx context.Context, key land.Key, branch string) (land.Land, time.Time, bool, error) {
	var raw string
	var at int64
	err := s.q.QueryRowContext(ctx, `SELECT body, ended_at FROM lands WHERE repo = ? AND ref = ? AND ended = 1 AND json_extract(body, '$.branch') = ? ORDER BY seq DESC LIMIT 1`,
		key.Repo, key.Ref, branch).Scan(&raw, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return land.Land{}, time.Time{}, false, nil
	}
	if err != nil {
		return land.Land{}, time.Time{}, false, err
	}
	var l land.Land
	if err := json.Unmarshal([]byte(raw), &l); err != nil {
		return land.Land{}, time.Time{}, false, err
	}
	return l, fromMicro(at), true, nil
}

func (s *Store) ListLands(ctx context.Context, f land.ListFilter, before int64, n int) ([]land.Listed, error) {
	if before <= 0 {
		before = math.MaxInt64
	}
	refs, err := json.Marshal(f.Refs)
	if err != nil {
		return nil, err
	}
	// The inner query sorts sequence numbers from the index lands_queue. It reads a body only for a filter on the state.
	const ofRefs = `repo = ? AND (? = 'null' OR ref IN (SELECT value FROM json_each(?)))`
	where, args := ofRefs+` AND (? = '' OR ref = ?) AND seq < ?`, []any{f.Repo, string(refs), string(refs), f.Ref, f.Ref, before}
	if f.State != "" {
		where, args = where+` AND ended = ? AND body ->> '$.state' = ?`, append(args, f.State.Ended(), string(f.State))
	}
	if f.After != "" {
		where, args = where+` AND seq < (SELECT seq FROM lands WHERE id = ? AND `+ofRefs+`)`, append(args, f.After, f.Repo, string(refs), string(refs))
	}
	rows, err := s.q.QueryContext(ctx, `SELECT seq, ended_at, body FROM lands WHERE seq IN (SELECT seq FROM lands WHERE `+where+` ORDER BY seq DESC LIMIT ?) ORDER BY seq DESC`, append(args, n)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []land.Listed
	for rows.Next() {
		var it land.Listed
		var ended int64
		if it.Land, err = decodeLand(framed{rows, []any{&it.Seq, &ended}, nil}); err != nil {
			return nil, err
		}
		if ended != 0 {
			it.Land.EndedAt = fromMicro(ended)
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func (s *Store) UnfinishedKeys(ctx context.Context) ([]land.Key, error) {
	rows, err := s.q.QueryContext(ctx, `SELECT DISTINCT repo, ref FROM lands WHERE ended = 0`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []land.Key
	for rows.Next() {
		var k land.Key
		if err := rows.Scan(&k.Repo, &k.Ref); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}
