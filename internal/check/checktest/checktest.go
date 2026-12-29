// Package checktest is the conformance suite of check.Store.
package checktest

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"go.majorcontext.com/ward/internal/check"
)

var at = time.Unix(2_000_000, 0).UTC()

func req(id, tree string) check.Request {
	return check.Request{ID: id, Repo: "r", Tree: tree, Hash: "h", Env: "e"}
}

func res(id, tree string, st check.Status) check.Result {
	return check.Result{RequestID: id, Repo: "r", Tree: tree, Hash: "h", Env: "e", Status: st}
}

func openIDs(t *testing.T, s check.Store) []string {
	t.Helper()
	open, err := s.OpenRequests(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range open {
		ids = append(ids, r.ID)
	}
	return ids
}

func want(t *testing.T, got []string, ids ...string) {
	t.Helper()
	if len(got) != len(ids) {
		t.Fatalf("got %v, want %v", got, ids)
	}
	for i := range ids {
		if got[i] != ids[i] {
			t.Fatalf("got %v, want %v", got, ids)
		}
	}
}

// Run runs the suite on a new Store from newStore for each case.
func Run(t *testing.T, newStore func(t *testing.T) check.Store) {
	ctx := context.Background()
	t.Run("one open request for a key, and none after a pass", func(t *testing.T) {
		s := newStore(t)
		if _, created, err := s.OpenRequest(ctx, req("a", "t")); err != nil || !created {
			t.Fatalf("first: created %v, err %v", created, err)
		}
		if got, created, err := s.OpenRequest(ctx, req("b", "t")); err != nil || created || got.ID != "a" {
			t.Fatalf("second: %+v created %v, err %v; want the open request a", got, created, err)
		}
		if _, err := s.AddResult(ctx, res("a", "t", check.StatusPass)); err != nil {
			t.Fatal(err)
		}
		if _, created, err := s.OpenRequest(ctx, req("c", "t")); err != nil || created {
			t.Fatalf("after a pass: created %v, err %v", created, err)
		}
		want(t, openIDs(t, s))
	})
	t.Run("a result closes its request once and orders by ID", func(t *testing.T) {
		s := newStore(t)
		for _, id := range []string{"a", "b"} {
			if _, _, err := s.OpenRequest(ctx, req(id, id)); err != nil {
				t.Fatal(err)
			}
		}
		if added, err := s.AddResult(ctx, res("a", "a", check.StatusFail)); err != nil || !added {
			t.Fatalf("first result: %v, %v", added, err)
		}
		if added, err := s.AddResult(ctx, res("a", "a", check.StatusPass)); err != nil || added {
			t.Fatalf("second result for one request: %v, %v", added, err)
		}
		want(t, openIDs(t, s), "b")
		if _, err := s.AddResult(ctx, res("b", "b", check.StatusFail)); err != nil {
			t.Fatal(err)
		}
		if n, err := s.MaxResultID(ctx); err != nil || n < 2 {
			t.Fatalf("max id = %d, %v", n, err)
		}
		got, err := s.Results(ctx, "r", "a", "h", "e", "")
		if err != nil || len(got) != 1 || got[0].RequestID != "a" || got[0].Status != check.StatusFail {
			t.Fatalf("results = %+v, %v", got, err)
		}
	})
	t.Run("no request opens for a key that has a fail after the mark of the caller", func(t *testing.T) {
		s := newStore(t)
		if _, _, err := s.OpenRequest(ctx, req("a", "t")); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddResult(ctx, res("a", "t", check.StatusFail)); err != nil {
			t.Fatal(err)
		}
		id, _ := s.MaxResultID(ctx)
		for _, c := range []struct {
			after   int64
			created bool
		}{{id - 1, false}, {id, true}} {
			r := req("b"+fmt.Sprint(c.after), "t")
			r.FailedAfter = &c.after
			if _, created, err := s.OpenRequest(ctx, r); err != nil || created != c.created {
				t.Fatalf("mark %d: created %v, err %v, want created %v", c.after, created, err, c.created)
			}
		}
	})
	t.Run("a result of a change key belongs to its base tree only", func(t *testing.T) {
		s := newStore(t)
		a, b := req("a", "t"), req("b", "t")
		a.KeyBase, b.KeyBase = "x", "y"
		for _, r := range []check.Request{a, b} {
			if _, created, err := s.OpenRequest(ctx, r); err != nil || !created {
				t.Fatalf("open %s: created %v, err %v", r.ID, created, err)
			}
		}
		pass := res("a", "t", check.StatusPass)
		pass.KeyBase = "x"
		if _, err := s.AddResult(ctx, pass); err != nil {
			t.Fatal(err)
		}
		want(t, openIDs(t, s), "b")
		for key, n := range map[string]int{"x": 1, "y": 0, "": 0} {
			if got, err := s.Results(ctx, "r", "t", "h", "e", key); err != nil || len(got) != n {
				t.Fatalf("results for base %q = %+v, %v; want %d", key, got, err, n)
			}
		}
	})
	t.Run("a request keeps its tree apart from the tree of its key", func(t *testing.T) {
		s := newStore(t)
		a, b := req("a", "t1"), req("b", "t2")
		a.KeyTree, b.KeyTree = "diff:d", "diff:d"
		if _, created, err := s.OpenRequest(ctx, a); err != nil || !created {
			t.Fatalf("open a: created %v, err %v", created, err)
		}
		if got, created, err := s.OpenRequest(ctx, b); err != nil || created || got.ID != "a" || got.Tree != "t1" {
			t.Fatalf("open b = %+v, created %v, err %v; want the open request a", got, created, err)
		}
		if got, ok, err := s.Request(ctx, "a"); err != nil || !ok || got.Tree != "t1" || got.Key().Tree != "diff:d" {
			t.Fatalf("request a = %+v, %v, %v", got, ok, err)
		}
		if _, err := s.AddResult(ctx, res("a", "diff:d", check.StatusPass)); err != nil {
			t.Fatal(err)
		}
		if got, err := s.Results(ctx, "r", "diff:d", "h", "e", ""); err != nil || len(got) != 1 {
			t.Fatalf("results of the key = %+v, %v", got, err)
		}
		if _, created, err := s.OpenRequest(ctx, b); err != nil || created {
			t.Fatalf("open b after the pass: created %v, err %v", created, err)
		}
	})
	t.Run("the runs of a tree list newest first with their lease, result and close", func(t *testing.T) {
		s := newStore(t)
		a, b, d, o := req("a", "t"), req("b", "t"), req("d", "t"), req("o", "o")
		a.BaseTree, b.BaseTree, b.Hash, d.Hash, d.KeyTree = "b1", "b2", "h2", "h3", "diff:x"
		for _, r := range []check.Request{a, b, d, o} {
			if _, _, err := s.OpenRequest(ctx, r); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := s.AddResult(ctx, res("a", "t", check.StatusFail)); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := s.Lease(ctx, []string{"r"}, "k", "l1", at, at.Add(time.Minute)); err != nil || !ok {
			t.Fatalf("lease: %v, %v", ok, err)
		}
		runs, err := s.Runs(ctx, check.RunFilter{Repo: "r", Trees: []string{"t"}}, 0, 10, at)
		if err != nil || len(runs) != 3 || runs[0].Request.ID != "d" || runs[1].Request.ID != "b" || runs[2].Request.ID != "a" {
			t.Fatalf("runs = %+v, %v", runs, err)
		}
		if !runs[1].Leased || runs[0].Leased || runs[2].Result == nil || runs[2].Result.Status != check.StatusFail || runs[2].ClosedAt.IsZero() || runs[2].Request.Open || runs[0].Request.Key().Tree != "diff:x" {
			t.Fatalf("runs = %+v", runs)
		}
		later, _ := s.Runs(ctx, check.RunFilter{Repo: "r", Trees: []string{"t"}}, runs[0].Seq, 1, at.Add(2*time.Minute))
		if len(later) != 1 || later[0].Request.ID != "b" || later[0].Leased {
			t.Fatalf("page after d at a later time = %+v", later)
		}
		if got, _ := s.Runs(ctx, check.RunFilter{Repo: "r", Trees: []string{"t"}, BaseTree: "b1"}, 0, 10, at); len(got) != 1 || got[0].Request.ID != "a" {
			t.Fatalf("runs on the base tree b1 = %+v", got)
		}
		if got, _ := s.Runs(ctx, check.RunFilter{Repo: "other", Trees: []string{"t"}}, 0, 10, at); len(got) != 0 {
			t.Fatalf("runs of another repository = %+v", got)
		}
		got, err := s.Runs(ctx, check.RunFilter{Repo: "r", IDs: []string{"a", "d", "none"}}, 0, 10, at)
		if err != nil || len(got) != 2 || got[0].Request.ID != "d" || got[1].Request.ID != "a" || got[1].Result == nil {
			t.Fatalf("runs by ID = %+v, %v", got, err)
		}
		if got, err := s.Runs(ctx, check.RunFilter{Repo: "other", IDs: []string{"a"}}, 0, 10, at); err != nil || len(got) != 0 {
			t.Fatalf("runs by ID of another repository = %+v, %v", got, err)
		}
	})
	t.Run("a pass closes the other open requests of its key", func(t *testing.T) {
		s := newStore(t)
		if _, _, err := s.OpenRequest(ctx, req("a", "t")); err != nil {
			t.Fatal(err)
		}
		if ok, err := s.Supersede(ctx, "a", time.Time{}, req("b", "t"), at); err != nil || !ok {
			t.Fatalf("supersede: %v, %v", ok, err)
		}
		if _, ok, err := s.Lease(ctx, []string{"r"}, "k", "l1", at, at.Add(time.Hour)); err != nil || !ok {
			t.Fatalf("lease: %v, %v", ok, err)
		}
		want(t, openIDs(t, s), "b")
		if _, err := s.AddResult(ctx, res("a", "t", check.StatusPass)); err != nil {
			t.Fatal(err)
		}
		want(t, openIDs(t, s))
		if ok, _ := s.RenewLease(ctx, "l1", "k", []string{"r"}, at.Add(2*time.Hour)); ok {
			t.Error("a lease of a request that a pass closed renewed")
		}
	})
	t.Run("a request that the caller changes after a read stays as stored", func(t *testing.T) {
		s := newStore(t)
		in := req("a", "t")
		in.Check.Run = []string{"go", "test"}
		if _, _, err := s.OpenRequest(ctx, in); err != nil {
			t.Fatal(err)
		}
		in.Check.Run[0] = "x"
		got, _, _ := s.Request(ctx, "a")
		got.Check.Run[1] = "y"
		if again, _, _ := s.Request(ctx, "a"); again.Check.Run[0] != "go" || again.Check.Run[1] != "test" {
			t.Fatalf("stored run = %v", again.Check.Run)
		}
	})
	t.Run("supersede keeps a request that a result ended", func(t *testing.T) {
		s := newStore(t)
		if _, _, err := s.OpenRequest(ctx, req("a", "t")); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddResult(ctx, res("a", "t", check.StatusFail)); err != nil {
			t.Fatal(err)
		}
		if ok, err := s.Supersede(ctx, "a", time.Time{}, req("b", "t"), at); err != nil || ok {
			t.Fatalf("supersede after a pass: %v, %v", ok, err)
		}
		want(t, openIDs(t, s))
	})
	t.Run("a live lease blocks supersede and a dead lease does not", func(t *testing.T) {
		s := newStore(t)
		if _, _, err := s.OpenRequest(ctx, req("a", "t")); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := s.Lease(ctx, []string{"r"}, "k", "l1", at, at.Add(time.Minute)); err != nil || !ok {
			t.Fatalf("lease: %v, %v", ok, err)
		}
		var le *check.LeasedError
		if ok, err := s.Supersede(ctx, "a", at, req("b", "t"), at.Add(time.Second)); ok || !errors.As(err, &le) || !le.Until.Equal(at.Add(time.Minute)) {
			t.Fatalf("supersede under a live lease: %v, %v", ok, err)
		}
		if ok, err := s.Supersede(ctx, "a", at, req("b", "t"), at.Add(time.Hour)); err != nil || !ok {
			t.Fatalf("supersede after the lease ended: %v, %v", ok, err)
		}
	})
	t.Run("supersede refuses a request that a lease accepted after the caller read it", func(t *testing.T) {
		s := newStore(t)
		_, _, _ = s.OpenRequest(ctx, req("a", "t"))
		_, _, _ = s.Lease(ctx, []string{"r"}, "k", "l1", at, at.Add(time.Minute))
		_, _, _ = s.Lease(ctx, []string{"r"}, "k", "l2", at.Add(time.Hour), at.Add(time.Hour))
		if ok, err := s.Supersede(ctx, "a", at, req("b", "t"), at.Add(2*time.Hour)); err != nil || ok {
			t.Fatalf("supersede on a stale acceptance: %v, %v", ok, err)
		}
	})
	t.Run("supersede of an unknown request does nothing", func(t *testing.T) {
		if ok, err := newStore(t).Supersede(ctx, "none", time.Time{}, req("b", "t"), at); err != nil || ok {
			t.Fatalf("supersede of an unknown request: %v, %v", ok, err)
		}
	})
	t.Run("a result keeps the key of its request", func(t *testing.T) {
		s := newStore(t)
		_, _, _ = s.OpenRequest(ctx, req("a", "t"))
		if ok, err := s.AddResult(ctx, res("a", "other", check.StatusPass)); ok || !errors.Is(err, check.ErrKeyMismatch) {
			t.Fatalf("result under another key: %v, %v, want ErrKeyMismatch", ok, err)
		}
		want(t, openIDs(t, s), "a")
		if got, _ := s.Results(ctx, "r", "other", "h", "e", ""); len(got) != 0 {
			t.Fatalf("results of the other key = %v", got)
		}
	})
	t.Run("a replacement keeps the key of its request", func(t *testing.T) {
		s := newStore(t)
		_, _, _ = s.OpenRequest(ctx, req("a", "t"))
		if ok, err := s.Supersede(ctx, "a", time.Time{}, req("b", "other"), at); ok || !errors.Is(err, check.ErrKeyMismatch) {
			t.Fatalf("replacement under another key: %v, %v, want ErrKeyMismatch", ok, err)
		}
		want(t, openIDs(t, s), "a")
	})
	t.Run("a request that cannot be stored changes nothing", func(t *testing.T) {
		s := newStore(t)
		_, _, _ = s.OpenRequest(ctx, req("a", "t"))
		_, _, _ = s.OpenRequest(ctx, req("c", "u"))
		if ok, err := s.Supersede(ctx, "a", time.Time{}, req("c", "t"), at); ok || err == nil {
			t.Fatalf("replacement with a used id: %v, %v, want an error", ok, err)
		}
		if _, created, err := s.OpenRequest(ctx, req("c", "z")); created || err == nil {
			t.Fatalf("open with a used id: created %v, err %v, want an error", created, err)
		}
		want(t, openIDs(t, s), "a", "c")
		if _, ok, err := s.Lease(ctx, []string{"r"}, "k", "l1", at, at.Add(time.Minute)); err != nil || !ok {
			t.Fatalf("lease: %v, %v", ok, err)
		}
		var le *check.LeasedError
		if _, err := s.Supersede(ctx, "a", at, req("c", "t"), at.Add(time.Second)); !errors.As(err, &le) {
			t.Fatalf("replacement of a leased request with a used id: err = %v, want a LeasedError", err)
		}
	})
	t.Run("a lease gives the oldest free request of the repositories and a dead lease frees it", func(t *testing.T) {
		s := newStore(t)
		other := req("x", "x")
		other.Repo = "other"
		for _, r := range []check.Request{other, req("a", "a"), req("b", "b")} {
			if _, _, err := s.OpenRequest(ctx, r); err != nil {
				t.Fatal(err)
			}
		}
		if _, ok, err := s.Lease(ctx, nil, "k", "l0", at, at.Add(time.Minute)); err != nil || ok {
			t.Fatalf("lease with no repositories: %v, %v", ok, err)
		}
		got, ok, err := s.Lease(ctx, []string{"r"}, "k", "l1", at, at.Add(time.Minute))
		if err != nil || !ok || got.ID != "a" || !got.AcceptedAt.Equal(at) {
			t.Fatalf("first lease: %+v, %v, %v", got, ok, err)
		}
		if got, _, _ = s.Lease(ctx, []string{"r"}, "k2", "l2", at, at.Add(time.Minute)); got.ID != "b" {
			t.Fatalf("second lease = %q, want b", got.ID)
		}
		if _, ok, _ = s.Lease(ctx, []string{"r"}, "k3", "l3", at, at.Add(time.Minute)); ok {
			t.Fatal("a third lease found a request with a live lease")
		}
		if got, ok, _ = s.Lease(ctx, []string{"r"}, "k3", "l3", at.Add(time.Hour), at.Add(2*time.Hour)); !ok || got.ID != "a" {
			t.Fatalf("lease after expiry = %+v, %v; want a again", got, ok)
		}
	})
	t.Run("the waiting count holds the open requests of the repositories with no live lease", func(t *testing.T) {
		s := newStore(t)
		other := req("x", "x")
		other.Repo = "other"
		for _, r := range []check.Request{req("a", "a"), req("b", "b"), other} {
			_, _, _ = s.OpenRequest(ctx, r)
		}
		waiting := func(n int, now time.Time, repos ...string) {
			t.Helper()
			if got, err := s.Waiting(ctx, repos, now); err != nil || got != n {
				t.Errorf("waiting of %v at %v = %d, %v; want %d", repos, now, got, err, n)
			}
		}
		waiting(0, at)
		waiting(2, at, "r")
		waiting(3, at, "r", "other")
		s.Lease(ctx, []string{"r"}, "k", "l1", at, at.Add(time.Minute))
		waiting(1, at, "r")
		waiting(2, at.Add(time.Minute), "r")
		s.AddResult(ctx, res("a", "a", check.StatusFail))
		waiting(1, at.Add(time.Minute), "r")
		ended, cancel := context.WithCancel(ctx)
		cancel()
		if n, err := s.Waiting(ended, []string{"r"}, at); err == nil {
			t.Errorf("waiting with an ended context = %d, want an error", n)
		}
	})
	t.Run("only the newest lease of the holder renews, on an open request of its repositories", func(t *testing.T) {
		s := newStore(t)
		if _, _, err := s.OpenRequest(ctx, req("a", "t")); err != nil {
			t.Fatal(err)
		}
		s.Lease(ctx, []string{"r"}, "k", "l1", at, at.Add(time.Minute))
		for _, c := range []struct {
			lease, kid string
			repos      []string
			ok         bool
		}{{"l1", "k", []string{"r"}, true}, {"l1", "other", []string{"r"}, false}, {"l1", "k", []string{"x"}, false}, {"l1", "k", nil, false}, {"nope", "k", []string{"r"}, false}} {
			if ok, err := s.RenewLease(ctx, c.lease, c.kid, c.repos, at.Add(time.Hour)); err != nil || ok != c.ok {
				t.Errorf("renew %+v = %v, %v", c, ok, err)
			}
		}
		for _, c := range []struct {
			kid   string
			repos []string
			now   time.Time
			ok    bool
		}{{"k", []string{"r"}, at, true}, {"k", []string{"r"}, at.Add(time.Hour), false}, {"other", []string{"r"}, at, false}, {"k", []string{"x"}, at, false}} {
			if repo, ok, err := s.LeaseRepo(ctx, "l1", c.kid, c.repos, c.now); err != nil || ok != c.ok || ok && repo != "r" {
				t.Errorf("lease repo %+v = %q, %v, %v", c, repo, ok, err)
			}
		}
		s.Lease(ctx, []string{"r"}, "k2", "l2", at.Add(2*time.Hour), at.Add(3*time.Hour))
		if _, ok, _ := s.LeaseRepo(ctx, "l1", "k", []string{"r"}, at.Add(30*time.Minute)); ok {
			t.Error("a replaced lease answered its repository")
		}
		if ok, _ := s.RenewLease(ctx, "l1", "k", []string{"r"}, at.Add(4*time.Hour)); ok {
			t.Error("a replaced lease renewed")
		}
		if held, err := s.Leased(ctx, "a", "k"); err != nil || !held {
			t.Errorf("leased k = %v, %v", held, err)
		}
		if held, _ := s.Leased(ctx, "a", "zz"); held {
			t.Error("leased zz")
		}
		s.AddResult(ctx, res("a", "t", check.StatusFail))
		if ok, _ := s.RenewLease(ctx, "l2", "k2", []string{"r"}, at.Add(5*time.Hour)); ok {
			t.Error("a lease of a closed request renewed")
		}
		if _, ok, _ := s.LeaseRepo(ctx, "l2", "k2", []string{"r"}, at.Add(2*time.Hour)); ok {
			t.Error("a lease of a closed request answered its repository")
		}
	})
}
