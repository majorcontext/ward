package prunetest

import (
	"testing"
	"time"

	"go.majorcontext.com/motte/meta"

	"go.majorcontext.com/ward/internal/audit"
	"go.majorcontext.com/ward/internal/check"
	"go.majorcontext.com/ward/internal/land"
	"go.majorcontext.com/ward/internal/prune"
)

type Store interface {
	prune.Store
	check.Store
	land.Store
	audit.Store
}

// Run checks that Prune drops what ended before the cutoff and keeps what is open or ended later, and every audit row: dropping an
// open request loses work. newStore gets the clock that stamps the end of a land and the close of a request.
func Run(t *testing.T, newStore func(t *testing.T, now func() time.Time) Store) {
	t.Helper()
	ctx := t.Context()
	now := time.Unix(1000, 0)
	s := newStore(t, func() time.Time { return now })
	for _, id := range []string{"old", "open", "late", "zero"} {
		if _, _, err := s.OpenRequest(ctx, check.Request{ID: id, Repo: "r", Tree: id, Hash: "h", Env: "e", Open: true}); err != nil {
			t.Fatal(err)
		}
		if err := s.InsertLand(ctx, land.Land{ID: id, Repo: "r", Ref: "main", State: land.Queued}, 1); err != nil {
			t.Fatal(err)
		}
	}
	end := func(id string, at time.Time) {
		now = at
		if _, err := s.AddResult(ctx, check.Result{RequestID: id, Repo: "r", Tree: id, Hash: "h", Env: "e", Status: check.StatusFail}); err != nil {
			t.Fatal(err)
		}
		if err := s.SaveLands(ctx, land.Land{ID: id, Repo: "r", Ref: "main", State: land.Failed}); err != nil {
			t.Fatal(err)
		}
	}
	end("old", time.Unix(10, 0))
	end("late", time.Unix(2000, 0))
	if _, _, err := s.Lease(ctx, []string{"r"}, "k", "lease", time.Unix(5, 0), time.Unix(6, 0)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.OpenRequest(ctx, check.Request{ID: "sup", Repo: "r", Tree: "sup", Hash: "h", Env: "e", Open: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Supersede(ctx, "sup", time.Time{}, check.Request{ID: "next", Repo: "r", Tree: "sup", Hash: "h", Env: "e", Open: true}, time.Unix(100, 0)); err != nil {
		t.Fatal(err)
	}
	now = time.Time{}
	end("zero", now)
	if _, err := s.Prune(ctx, now.Add(time.Microsecond)); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.Request(ctx, "zero"); !ok {
		t.Error("a request closed at the zero time was pruned before its own time")
	}
	if _, err := s.Prune(ctx, time.Unix(1500, 0)); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{"old": false, "open": true, "late": true, "sup": false, "next": true, "zero": false} {
		if _, ok, err := s.Request(ctx, id); err != nil || ok != want {
			t.Errorf("request %s present = %v (%v), want %v", id, ok, err, want)
		}
		if _, ok, err := s.Land(ctx, id); id != "sup" && id != "next" && (err != nil || ok != want) {
			t.Errorf("land %s present = %v (%v), want %v", id, ok, err, want)
		}
	}
	top, err := s.Runs(ctx, check.RunFilter{Repo: "r", Trees: []string{"sup"}}, 0, 1, now)
	if err != nil || len(top) != 1 {
		t.Fatalf("runs of sup = %+v, %v", top, err)
	}
	now = time.Unix(2500, 0)
	for id, tree := range map[string]string{"open": "open", "next": "sup"} {
		if _, err := s.AddResult(ctx, check.Result{RequestID: id, Repo: "r", Tree: tree, Hash: "h", Env: "e", Status: check.StatusFail}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Prune(ctx, time.Unix(3000, 0)); err != nil {
		t.Fatal(err)
	}
	if rows, _, err := s.Audit(ctx, meta.AuditFilter{}, "", 0); err != nil || len(rows) != 3 {
		t.Errorf("audit after the prune of every land that ended = %+v, %v, want the 3 rows", rows, err)
	}
	if _, _, err := s.OpenRequest(ctx, check.Request{ID: "after", Repo: "r", Tree: "after", Hash: "h", Env: "e", Open: true}); err != nil {
		t.Fatal(err)
	}
	if after, err := s.Runs(ctx, check.RunFilter{Repo: "r", Trees: []string{"after"}}, 0, 1, now); err != nil || len(after) != 1 || after[0].Seq <= top[0].Seq {
		t.Fatalf("a request after a prune of the newest ones has the sequence %+v, want above %d", after, top[0].Seq)
	}
}
