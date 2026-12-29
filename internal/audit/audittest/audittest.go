// Package audittest is the conformance suite of audit.Store.
package audittest

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"go.majorcontext.com/motte/meta"

	"go.majorcontext.com/ward/internal/audit"
	"go.majorcontext.com/ward/internal/land"
)

type Store interface {
	audit.Store
	land.Store
}

// Run runs the suite. newStore gets the clock that stamps the end of a land.
func Run(t *testing.T, newStore func(t *testing.T, now func() time.Time) Store) {
	t.Helper()
	ctx, base := t.Context(), time.Unix(2_000_000, 0).UTC()
	seed := func(t *testing.T) (Store, func(minute int, repo string, a meta.Actor)) {
		now, n := base, 0
		s := newStore(t, func() time.Time { return now })
		add := func(minute int, repo string, a meta.Actor) {
			t.Helper()
			n++
			l := land.Land{ID: fmt.Sprint("land", n), Repo: repo, Ref: "main", State: land.Queued, Actor: a}
			err := s.InsertLand(ctx, l, 1)
			now, l.State = base.Add(time.Duration(minute)*time.Minute), land.Landed
			if err := errors.Join(err, s.SaveLands(ctx, l)); err != nil {
				t.Fatal(err)
			}
		}
		add(0, "r1", meta.Actor{Principal: "a@b", Device: "dk_1", Class: meta.KeyFile})
		add(1, "r2", meta.Actor{Principal: "a@b", Device: "dk_1", Agent: "ak_1", Label: "bot", Class: meta.KeyEnclave})
		add(2, "r1", meta.Actor{Principal: "c@d"})
		return s, add
	}
	minutes := func(es []meta.AuditEntry) (out []int) {
		for _, e := range es {
			out = append(out, int(e.At.Sub(base)/time.Minute))
		}
		return out
	}
	t.Run("entries filter by principal, key, repository and time", func(t *testing.T) {
		s, _ := seed(t)
		for _, c := range []struct {
			f    meta.AuditFilter
			want []int
		}{
			{meta.AuditFilter{}, []int{2, 1, 0}},
			{meta.AuditFilter{Principal: "a@b"}, []int{1, 0}},
			{meta.AuditFilter{Kid: "dk_1"}, []int{1, 0}},
			{meta.AuditFilter{Kid: "ak_1"}, []int{1}},
			{meta.AuditFilter{Repo: "r1"}, []int{2, 0}},
			{meta.AuditFilter{Repo: "r1", Principal: "a@b"}, []int{0}},
			{meta.AuditFilter{Since: base.Add(time.Minute)}, []int{2, 1}},
			{meta.AuditFilter{Since: base.Add(time.Minute + 1)}, []int{2}},
			{meta.AuditFilter{Principal: "none"}, nil},
		} {
			got, next, err := s.Audit(ctx, c.f, "", 0)
			if err != nil || next != "" || !slices.Equal(minutes(got), c.want) {
				t.Errorf("filter %+v = minutes %v, cursor %q, %v, want %v", c.f, minutes(got), next, err, c.want)
			}
		}
	})
	t.Run("pages are newest first, lose no tie and do not move when a row is added", func(t *testing.T) {
		s, add := seed(t)
		add(2, "r3", meta.Actor{})
		add(2, "r4", meta.Actor{})
		var got []meta.AuditEntry
		for cursor, more := "", true; more; more = cursor != "" {
			page, next, err := s.Audit(ctx, meta.AuditFilter{}, cursor, 2)
			if err != nil || len(page) == 0 || len(page) > 2 {
				t.Fatalf("page = %+v, %v, want 1 or 2 entries", page, err)
			}
			if cursor == "" {
				add(9, "r5", meta.Actor{})
			}
			got, cursor = append(got, page...), next
		}
		if !slices.Equal(minutes(got), []int{2, 2, 2, 1, 0}) || got[0].ID <= got[1].ID || got[1].ID <= got[2].ID {
			t.Errorf("pages = %+v, want the five first entries, ties by ID descending", got)
		}
		if _, _, err := s.Audit(ctx, meta.AuditFilter{}, "nope", 2); !errors.Is(err, meta.ErrBadCursor) {
			t.Errorf("a cursor that does not parse: err = %v, want ErrBadCursor", err)
		}
		if page, _, err := s.Audit(ctx, meta.AuditFilter{}, fmt.Sprintf("%d.x", base.UnixMicro()), 2); err != nil || !slices.Equal(minutes(page), []int{0}) {
			t.Errorf("a position that no page gave: minutes %v, %v, want 0", minutes(page), err)
		}
	})
}
