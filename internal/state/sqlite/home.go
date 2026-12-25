package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"go.majorcontext.com/ward/internal/home"
	"go.majorcontext.com/ward/internal/land"
)

var _ home.Store = (*Store)(nil)

func decodePassed(row scanner) (home.Land, bool, error) {
	var raw string
	if err := row.Scan(&raw); errors.Is(err, sql.ErrNoRows) {
		return home.Land{}, false, nil
	} else if err != nil {
		return home.Land{}, false, err
	}
	var l home.Land
	err := json.Unmarshal([]byte(raw), &l)
	return l, err == nil, err
}

const selectPassed = `SELECT body FROM passed_lands WHERE id = ?`

func (s *Store) PassLand(ctx context.Context, l home.Land) (home.Land, error) {
	raw, err := json.Marshal(l)
	if err != nil {
		return home.Land{}, err
	}
	err = s.tx(ctx, func(tx stmtTx) error {
		first, ok, err := decodePassed(tx.QueryRowContext(ctx, selectPassed, l.ID))
		if err != nil || ok {
			l = first
			return err
		}
		if _, err := decodeLand(tx.QueryRowContext(ctx, selectLand, l.ID)); err == nil {
			return land.ErrIDInUse
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		now := s.now()
		if _, err := tx.ExecContext(ctx, `INSERT INTO passed_lands (id, body, created_at) VALUES (?, ?, ?)`, l.ID, string(raw), micro(now)); err != nil {
			return err
		}
		return insertAudit(ctx, tx, l.AuditEntry(now))
	})
	return l, err
}

func (s *Store) PassedLand(ctx context.Context, id string) (home.Land, bool, error) {
	return decodePassed(s.q.QueryRowContext(ctx, selectPassed, id))
}
