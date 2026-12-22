package memory

import (
	"cmp"
	"context"
	"math"
	"slices"
	"time"

	"go.majorcontext.com/motte/meta"
)

func (s *Store) Audit(_ context.Context, f meta.AuditFilter, cursor string, limit int) ([]meta.AuditEntry, string, error) {
	limit = meta.AuditLimit(limit)
	last := meta.AuditEntry{At: time.UnixMicro(math.MaxInt64)}
	if cursor != "" {
		var err error
		if last.At, last.ID, err = meta.ParseAuditCursor(cursor); err != nil {
			return nil, "", err
		}
	}
	newestFirst := func(a, b meta.AuditEntry) int {
		return cmp.Or(cmp.Compare(b.At.UnixMicro(), a.At.UnixMicro()), cmp.Compare(b.ID, a.ID))
	}
	defer s.lock()()
	var out []meta.AuditEntry
	for _, e := range s.audit {
		a := e.Actor
		if (f.Principal == "" || a.Principal == f.Principal) && (f.Kid == "" || a.Device == f.Kid || a.Agent == f.Kid) &&
			(f.Repo == "" || e.Repo == f.Repo) && !e.At.Before(f.Since) && newestFirst(last, e) < 0 {
			out = append(out, e)
		}
	}
	slices.SortFunc(out, newestFirst)
	page, next := meta.AuditPage(out, limit)
	return page, next, nil
}
