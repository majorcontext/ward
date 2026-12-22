package sqlite

import (
	"context"
	"math"
	"time"

	"go.majorcontext.com/motte/meta"

	"go.majorcontext.com/ward/internal/audit"
)

var _ audit.Store = (*Store)(nil)

const auditColumns = `id, at, route, repo, ref, result, principal, device, agent, label, class, request_id`

// insertAudit runs in the transaction of the change that e records, so neither exists without the other.
func insertAudit(ctx context.Context, tx stmtTx, e meta.AuditEntry) error {
	a := e.Actor
	_, err := tx.ExecContext(ctx, `INSERT INTO audit (`+auditColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.ID, micro(e.At), e.Route, e.Repo, e.Ref, e.Result, a.Principal, a.Device, a.Agent, a.Label, string(a.Class), e.RequestID)
	return err
}

func (s *Store) Audit(ctx context.Context, f meta.AuditFilter, cursor string, limit int) ([]meta.AuditEntry, string, error) {
	limit = meta.AuditLimit(limit)
	before, beforeID := int64(math.MaxInt64), ""
	if cursor != "" {
		at, id, err := meta.ParseAuditCursor(cursor)
		if err != nil {
			return nil, "", err
		}
		before, beforeID = at.UnixMicro(), id
	}
	rows, err := s.q.QueryContext(ctx, `SELECT `+auditColumns+` FROM audit
		WHERE (?1 = '' OR principal = ?1) AND (?2 = '' OR device = ?2 OR agent = ?2) AND (?3 = '' OR repo = ?3) AND at >= ?4
			AND (at < ?5 OR (at = ?5 AND id < ?6)) ORDER BY at DESC, id DESC LIMIT ?7`,
		f.Principal, f.Kid, f.Repo, f.Since.Add(time.Microsecond-1).UnixMicro(), before, beforeID, limit+1)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = rows.Close() }()
	var out []meta.AuditEntry
	for rows.Next() {
		var e meta.AuditEntry
		var at int64
		if err := rows.Scan(&e.ID, &at, &e.Route, &e.Repo, &e.Ref, &e.Result, &e.Actor.Principal, &e.Actor.Device, &e.Actor.Agent, &e.Actor.Label, &e.Actor.Class, &e.RequestID); err != nil {
			return nil, "", err
		}
		e.At = fromMicro(at)
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	page, next := meta.AuditPage(out, limit)
	return page, next, nil
}
