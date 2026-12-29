// Package hometest is the conformance suite of home.Store.
package hometest

import (
	"errors"
	"testing"
	"time"

	"go.majorcontext.com/motte/meta"

	"go.majorcontext.com/ward/internal/audit"
	"go.majorcontext.com/ward/internal/home"
	"go.majorcontext.com/ward/internal/land"
	"go.majorcontext.com/ward/internal/prune"
)

// Store is the passed lands, the trail of them and their prune.
type Store interface {
	home.Store
	land.Store
	audit.Store
	prune.Store
}

// Run checks that the first request of an ID wins with one audit row, that a land of this ward and a passed one never share an ID, and that a prune drops the land and keeps the row.
// newStore gets the clock that stamps a land.
func Run(t *testing.T, newStore func(t *testing.T, now func() time.Time) Store) {
	t.Helper()
	ctx, at := t.Context(), time.Unix(1000, 0).UTC()
	s := newStore(t, func() time.Time { return at })
	first := home.Land{ID: "land-0001", Repo: "native:r", Ref: "main", Branch: "x", Base: "b", DeleteBranch: true, Home: "east", Actor: meta.Actor{Principal: "dev@example.test", Device: "dk_1", Class: meta.KeyFile, Label: "bot"}}
	other := first
	other.Branch, other.Home = "y", "west"
	for _, l := range []home.Land{first, other} {
		if got, err := s.PassLand(ctx, l); err != nil || got != first {
			t.Fatalf("pass = %+v, %v, want the first land %+v", got, err, first)
		}
	}
	if got, ok, err := s.PassedLand(ctx, first.ID); err != nil || !ok || got != first {
		t.Errorf("land = %+v, %v, %v, want %+v", got, ok, err, first)
	}
	if err := s.InsertLand(ctx, land.Land{ID: first.ID, Repo: "native:r", Ref: "main"}, 1); !errors.Is(err, land.ErrIDInUse) {
		t.Errorf("a land of this ward with the ID of a passed one: err = %v, want ErrIDInUse", err)
	}
	if err := s.InsertLand(ctx, land.Land{ID: "land-0002", Repo: "native:r", Ref: "main"}, 1); err != nil {
		t.Fatal(err)
	}
	other.ID = "land-0002"
	if _, err := s.PassLand(ctx, other); !errors.Is(err, land.ErrIDInUse) {
		t.Errorf("a passed land with the ID of a land of this ward: err = %v, want ErrIDInUse", err)
	}
	for _, c := range []struct {
		before time.Time
		want   bool
	}{{at, true}, {at.Add(time.Second), false}} {
		if _, err := s.Prune(ctx, c.before); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := s.PassedLand(ctx, first.ID); err != nil || ok != c.want {
			t.Errorf("after the prune before %v: present = %v, %v, want %v", c.before, ok, err, c.want)
		}
	}
	rows, _, err := s.Audit(ctx, meta.AuditFilter{}, "", 0)
	if err != nil || len(rows) != 1 || rows[0].Result != "passed" || rows[0].Actor != first.Actor || !rows[0].At.Equal(at) {
		t.Errorf("audit = %+v, %v, want one row passed", rows, err)
	}
}
