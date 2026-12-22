package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"go.majorcontext.com/motte/meta"

	"go.majorcontext.com/ward/internal/identity/devicekey"
)

var _ devicekey.Store = (*Store)(nil)

// insertKey returns meta.ErrExists when the kid is taken.
func insertKey(ctx context.Context, tx stmtTx, k meta.Key) error {
	scopes, err := json.Marshal(append([]string{}, k.Scopes...))
	if err != nil {
		return err
	}
	repos, err := json.Marshal(append([]string{}, k.Repos...))
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO keys (kid, principal, public_key, class, scopes, repos, created_at, revoked_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (kid) DO NOTHING`,
		k.Kid, k.Principal, append([]byte{}, k.Public...), string(k.Class), string(scopes), string(repos), micro(k.CreatedAt), micro(k.RevokedAt))
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	return meta.ErrExists
}

func auditKey(ctx context.Context, tx stmtTx, at time.Time, e meta.AuditEntry) error {
	e.At = at
	return insertAudit(ctx, tx, e)
}

func (s *Store) CreateKey(ctx context.Context, k meta.Key, actor meta.Actor) error {
	return s.tx(ctx, func(tx stmtTx) error {
		if err := insertKey(ctx, tx, k); err != nil {
			return err
		}
		return auditKey(ctx, tx, k.CreatedAt, meta.KeyAudit(meta.KeyAddRoute, meta.KeyAdded, k.Kid, actor))
	})
}

func (s *Store) Keys(ctx context.Context) ([]meta.Key, error) {
	rows, err := s.q.QueryContext(ctx, `SELECT kid, principal, public_key, class, scopes, repos, created_at, revoked_at FROM keys ORDER BY created_at, kid`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []meta.Key
	for rows.Next() {
		var k meta.Key
		var scopes, repos string
		var created, revoked int64
		if err := rows.Scan(&k.Kid, &k.Principal, &k.Public, &k.Class, &scopes, &repos, &created, &revoked); err != nil {
			return nil, err
		}
		if err := errors.Join(json.Unmarshal([]byte(scopes), &k.Scopes), json.Unmarshal([]byte(repos), &k.Repos)); err != nil {
			return nil, err
		}
		k.CreatedAt, k.RevokedAt = fromMicro(created), fromMicro(revoked)
		out = append(out, k)
	}
	return out, rows.Err()
}

func (s *Store) RevokeKey(ctx context.Context, kid string, at time.Time, actor meta.Actor) error {
	return s.tx(ctx, func(tx stmtTx) error {
		res, err := tx.ExecContext(ctx, `UPDATE keys SET revoked_at = CASE WHEN revoked_at = 0 THEN ? ELSE revoked_at END WHERE kid = ?`, micro(at), kid)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err == nil && n == 0 {
			if !meta.IsAgentKid(kid) {
				return meta.ErrNotFound
			}
			err = insertKey(ctx, tx, meta.Key{Kid: kid, Class: meta.KeyAgent, CreatedAt: at, RevokedAt: at})
		}
		if err != nil {
			return err
		}
		return auditKey(ctx, tx, at, meta.KeyAudit(meta.KeyRevokeRoute, meta.KeyRevoked, kid, actor))
	})
}
