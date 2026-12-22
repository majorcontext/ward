// Package audit is the seam of the audit trail: one row for each land that ended and for each change of the key registry.
package audit

import (
	"context"

	"go.majorcontext.com/motte/meta"
)

// Store reads the trail. It has no write: a store that keeps lands or keys adds the row in the transaction of the change.
type Store interface {
	// Audit lists at most limit entries that match f, newest first, ties by ID descending. meta.AuditLimit clamps limit.
	// cursor is empty for the first page and the returned cursor for the next; the returned cursor is empty after the last
	// page. A page holds the entries that are older than the cursor, so a write between two calls never moves a page. A
	// cursor that does not parse is meta.ErrBadCursor; any other is a position, whether or not Audit gave it.
	Audit(ctx context.Context, f meta.AuditFilter, cursor string, limit int) ([]meta.AuditEntry, string, error)
}
