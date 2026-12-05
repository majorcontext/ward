// Package syncertest is the conformance suite of syncer.Syncer.
package syncertest

import (
	"context"
	"errors"
	"github.com/majorcontext/ward/internal/syncer"
	"testing"

	"github.com/majorcontext/ward/internal/gitremote"
)

// World is the stores that a Syncer talks to: a source of commits, a remote, and a place that makes commits.
type World interface {
	// Syncer returns an instance with an empty clone cache over the same stores. Every instance sees the same refs.
	Syncer() syncer.Syncer
	SourceURL() string
	RemoteURL() string
	// Commit makes a commit with the parents and returns it. A new commit adds ObjectsPerCommit objects.
	Commit(parents ...string) string
	ObjectsPerCommit() int
	// Publish makes the commit and its history reachable at ref of the store at url, without a lease.
	Publish(url, ref, commit string)
	Refs(url string) map[string]string
	// BreakRemote makes every later push to the remote fail as a whole.
	BreakRemote()
}

func sourceFailure(r syncer.Result) *syncer.SourceError {
	var se *syncer.SourceError
	if errors.As(r.Err, &se) {
		return se
	}
	return nil
}

func source(w World, cred func(context.Context) (gitremote.Cred, error)) syncer.Source {
	return syncer.Source{URL: w.SourceURL(), Cred: cred}
}

func noCred(context.Context) (gitremote.Cred, error) { return gitremote.Cred{}, nil }

func pushWith(w World, cred func(context.Context) (gitremote.Cred, error), specs ...gitremote.PushSpec) (map[string]syncer.Result, error) {
	return w.Syncer().Push(context.Background(), syncer.PushRequest{Repo: "r", Source: source(w, cred), Remote: syncer.Endpoint{URL: w.RemoteURL()}, Specs: specs})
}

func push(w World, specs ...gitremote.PushSpec) (map[string]syncer.Result, error) {
	return pushWith(w, noCred, specs...)
}

func Run(t *testing.T, newWorld func(t *testing.T) World) {
	ctx := context.Background()
	t.Run("a push moves a ref under a lease on absence and refuses a stale lease", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		c := w.Commit()
		w.Publish(w.SourceURL(), "refs/heads/x", c)
		res, err := push(w, gitremote.PushSpec{Ref: "refs/heads/main", Commit: c, LeaseSet: true})
		if err != nil || res["refs/heads/main"].Outcome != gitremote.OK || w.Refs(w.RemoteURL())["refs/heads/main"] != c {
			t.Fatalf("push = %v, %v, remote %v", res, err, w.Refs(w.RemoteURL()))
		}
		c2 := w.Commit(c)
		w.Publish(w.SourceURL(), "refs/heads/y", c2)
		res, err = push(w, gitremote.PushSpec{Ref: "refs/heads/main", Commit: c2, LeaseSet: true, Lease: "0000000000000000000000000000000000000000"})
		if err != nil || res["refs/heads/main"].Outcome != gitremote.Stale {
			t.Fatalf("stale push = %v, %v", res, err)
		}
	})
	t.Run("a push deletes a ref and a delete of a missing ref succeeds", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		c := w.Commit()
		w.Publish(w.SourceURL(), "refs/heads/x", c)
		push(w, gitremote.PushSpec{Ref: "refs/heads/main", Commit: c})
		res, err := push(w, gitremote.PushSpec{Ref: "refs/heads/main"}, gitremote.PushSpec{Ref: "refs/heads/none"})
		if err != nil || res["refs/heads/main"].Outcome != gitremote.OK || res["refs/heads/none"].Outcome != gitremote.OK || len(w.Refs(w.RemoteURL())) != 0 {
			t.Fatalf("delete = %v, %v, remote %v", res, err, w.Refs(w.RemoteURL()))
		}
	})
	t.Run("a failing fetch or a failing credential fails the updates alone and the deletes go", func(t *testing.T) {
		t.Parallel()
		for name, cred := range map[string]func(context.Context) (gitremote.Cred, error){
			"fetch": noCred,
			"cred":  func(context.Context) (gitremote.Cred, error) { return gitremote.Cred{}, errors.New("no credential") },
		} {
			w := newWorld(t)
			held := w.Commit()
			w.Publish(w.SourceURL(), "refs/heads/held", held)
			w.Publish(w.RemoteURL(), "refs/heads/gone", held)
			missing := w.Commit(held)
			if name == "cred" {
				w.Publish(w.SourceURL(), "refs/heads/missing", missing)
			}
			res, err := pushWith(w, cred, gitremote.PushSpec{Ref: "refs/heads/update", Commit: missing}, gitremote.PushSpec{Ref: "refs/heads/gone"})
			up, gone := res["refs/heads/update"], res["refs/heads/gone"]
			if err != nil || len(res) != 2 || sourceFailure(up) == nil || gone.Err != nil || gone.Outcome != gitremote.OK {
				t.Fatalf("%s: res = %+v, %v", name, res, err)
			}
			if name == "cred" && sourceFailure(up).Transport {
				t.Fatalf("a credential failure is not a transport failure: %+v", up)
			}
			if refs := w.Refs(w.RemoteURL()); len(refs) != 0 {
				t.Fatalf("%s: the update reached the remote or the delete did not: %v", name, refs)
			}
		}
	})
	t.Run("a batch of deletes never asks for the source credential", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		c := w.Commit()
		w.Publish(w.RemoteURL(), "refs/heads/gone", c)
		asked := false
		res, err := pushWith(w, func(context.Context) (gitremote.Cred, error) { asked = true; return gitremote.Cred{}, nil }, gitremote.PushSpec{Ref: "refs/heads/gone"})
		if err != nil || asked || res["refs/heads/gone"].Outcome != gitremote.OK {
			t.Fatalf("res = %+v, %v, asked = %v", res, err, asked)
		}
	})
	t.Run("a push that fails as a whole gives each spec a result and keeps the source failure of an update", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		missing := w.Commit()
		w.BreakRemote()
		res, err := push(w, gitremote.PushSpec{Ref: "refs/heads/update", Commit: missing}, gitremote.PushSpec{Ref: "refs/heads/gone"})
		if err != nil || len(res) != 2 || sourceFailure(res["refs/heads/update"]) == nil || res["refs/heads/gone"].Err == nil || sourceFailure(res["refs/heads/gone"]) != nil {
			t.Fatalf("res = %+v, %v", res, err)
		}
	})
	t.Run("one commit that the source lacks fails only its own update", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		have := w.Commit()
		w.Publish(w.SourceURL(), "refs/heads/have", have)
		lacking := w.Commit()
		w.Publish(w.RemoteURL(), "refs/heads/gone", have)
		res, err := push(w, gitremote.PushSpec{Ref: "refs/heads/up", Commit: have}, gitremote.PushSpec{Ref: "refs/heads/lack", Commit: lacking}, gitremote.PushSpec{Ref: "refs/heads/gone"})
		if err != nil || res["refs/heads/up"].Err != nil || res["refs/heads/up"].Outcome != gitremote.OK || sourceFailure(res["refs/heads/lack"]) == nil || res["refs/heads/gone"].Err != nil {
			t.Fatalf("res = %+v, %v", res, err)
		}
		if refs := w.Refs(w.RemoteURL()); refs["refs/heads/up"] != have || refs["refs/heads/lack"] != "" {
			t.Fatalf("remote = %v", refs)
		}
	})
	t.Run("a push with an ended context returns the error and changes nothing, also when it ends in the credential", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		c := w.Commit()
		w.Publish(w.RemoteURL(), "refs/heads/gone", c)
		ended, cancel := context.WithCancel(ctx)
		cancel()
		res, err := w.Syncer().Push(ended, syncer.PushRequest{Repo: "r", Source: source(w, noCred), Remote: syncer.Endpoint{URL: w.RemoteURL()}, Specs: []gitremote.PushSpec{{Ref: "refs/heads/gone"}}})
		if err == nil || res != nil || w.Refs(w.RemoteURL())["refs/heads/gone"] != c {
			t.Fatalf("res = %+v, %v, remote %v", res, err, w.Refs(w.RemoteURL()))
		}
		missing := w.Commit()
		during, stop := context.WithCancel(ctx)
		res, err = w.Syncer().Push(during, syncer.PushRequest{Repo: "r", Source: source(w, func(context.Context) (gitremote.Cred, error) { stop(); return gitremote.Cred{}, during.Err() }),
			Remote: syncer.Endpoint{URL: w.RemoteURL()}, Specs: []gitremote.PushSpec{{Ref: "refs/heads/update", Commit: missing}, {Ref: "refs/heads/gone"}}})
		if err == nil || res != nil || w.Refs(w.RemoteURL())["refs/heads/gone"] != c {
			t.Fatalf("a context that ends in the credential: res = %+v, %v, remote %v", res, err, w.Refs(w.RemoteURL()))
		}
	})
	t.Run("a seed plan counts the objects that a merge adds from every parent", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		a := w.Commit()
		b := w.Commit(a)
		c := w.Commit(a)
		d := w.Commit(b, c)
		w.Publish(w.RemoteURL(), "refs/heads/main", d)
		plan, err := w.Syncer().SeedPlan(ctx, syncer.SeedPlanRequest{Repo: "r", Remote: syncer.Endpoint{URL: w.RemoteURL()}, Patterns: []string{"*"}, TargetRefs: map[string]string{},
			Limits: syncer.SeedLimits{Objects: 3 * w.ObjectsPerCommit(), Packed: 1 << 40, Inflated: 1 << 40}})
		if err != nil || len(plan) < 2 || plan[len(plan)-1].Commit != d {
			t.Fatalf("plan = %+v, %v", plan, err)
		}
	})
	t.Run("a credential failure fails only the specs that need the source and keeps the clone", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		cached := w.Commit()
		w.Publish(w.SourceURL(), "refs/heads/cached", cached)
		sy := w.Syncer()
		warm := syncer.PushRequest{Repo: "r", Source: source(w, noCred), Remote: syncer.Endpoint{URL: w.RemoteURL()}, Specs: []gitremote.PushSpec{{Ref: "refs/heads/cached", Commit: cached}}}
		if res, err := sy.Push(ctx, warm); err != nil || res["refs/heads/cached"].Err != nil {
			t.Fatalf("warm push = %+v, %v", res, err)
		}
		missing := w.Commit()
		w.Publish(w.SourceURL(), "refs/heads/missing", missing)
		res, err := sy.Push(ctx, syncer.PushRequest{Repo: "r", Source: source(w, func(context.Context) (gitremote.Cred, error) { return gitremote.Cred{}, errors.New("denied") }), Remote: syncer.Endpoint{URL: w.RemoteURL()},
			Specs: []gitremote.PushSpec{{Ref: "refs/heads/cached", Commit: cached}, {Ref: "refs/heads/other", Commit: missing}}})
		if err != nil || res["refs/heads/cached"].Err != nil || sourceFailure(res["refs/heads/other"]) == nil {
			t.Fatalf("res = %+v, %v", res, err)
		}
	})
	t.Run("a seed plan splits a history by the limit and a push source on a fresh instance carries it out", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		c1 := w.Commit()
		c2 := w.Commit(c1)
		c3 := w.Commit(c2)
		w.Publish(w.RemoteURL(), "refs/heads/main", c3)
		req := func(objects int) syncer.SeedPlanRequest {
			return syncer.SeedPlanRequest{Repo: "r", Remote: syncer.Endpoint{URL: w.RemoteURL()}, Patterns: []string{"*"}, TargetRefs: map[string]string{},
				Limits: syncer.SeedLimits{Objects: objects, Packed: 1 << 40, Inflated: 1 << 40}}
		}
		whole, err := w.Syncer().SeedPlan(ctx, req(1<<20))
		if err != nil || len(whole) != 1 || whole[0].Commit != c3 || whole[0].Stored != "main" || whole[0].Lease != "" {
			t.Fatalf("whole plan = %+v, %v", whole, err)
		}
		plan, err := w.Syncer().SeedPlan(ctx, req(w.ObjectsPerCommit()))
		if err != nil || len(plan) != 3 || plan[0].Commit != c1 || plan[1].Lease != c1 || plan[2].Commit != c3 {
			t.Fatalf("chunked plan = %+v, %v", plan, err)
		}
		fresh := w.Syncer()
		for _, p := range plan {
			res, err := fresh.PushSource(ctx, syncer.PushSourceRequest{Repo: "r", Target: syncer.Endpoint{URL: w.SourceURL()}, Origin: syncer.Endpoint{URL: w.RemoteURL()},
				Specs: []gitremote.PushSpec{{Ref: p.Git, Commit: p.Commit, Lease: p.Lease, LeaseSet: true}}})
			if err != nil || res[p.Git] != gitremote.OK {
				t.Fatalf("push source %+v = %v, %v", p, res, err)
			}
		}
		if got := w.Refs(w.SourceURL())["refs/heads/main"]; got != c3 {
			t.Fatalf("source main = %q, want %q", got, c3)
		}
		resumed := req(w.ObjectsPerCommit())
		resumed.TargetRefs = map[string]string{"main": c2}
		if plan, err := w.Syncer().SeedPlan(ctx, resumed); err != nil || len(plan) != 1 || plan[0].Lease != c2 || plan[0].Commit != c3 {
			t.Fatalf("resumed plan = %+v, %v", plan, err)
		}
	})
	t.Run("a seed plan makes a push of its own for a commit that exceeds a limit", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		c1 := w.Commit()
		c2 := w.Commit(c1)
		c3 := w.Commit(c2)
		w.Publish(w.RemoteURL(), "refs/heads/main", c3)
		big := int64(1 << 40)
		for name, limits := range map[string]syncer.SeedLimits{
			"objects":  {Objects: 1, Packed: big, Inflated: big},
			"packed":   {Objects: 1 << 20, Packed: 1, Inflated: big},
			"inflated": {Objects: 1 << 20, Packed: big, Inflated: 1},
		} {
			plan, err := w.Syncer().SeedPlan(ctx, syncer.SeedPlanRequest{Repo: "r", Remote: syncer.Endpoint{URL: w.RemoteURL()}, Patterns: []string{"*"}, TargetRefs: map[string]string{}, Limits: limits})
			if err != nil || len(plan) != 3 || plan[0].Commit != c1 || plan[2].Commit != c3 {
				t.Errorf("limit %s: plan = %+v, %v, want one push for each commit", name, plan, err)
			}
		}
	})
	t.Run("a push source deletes a ref with no origin", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		c := w.Commit()
		w.Publish(w.SourceURL(), "refs/heads/x", c)
		res, err := w.Syncer().PushSource(ctx, syncer.PushSourceRequest{Repo: "r", Target: syncer.Endpoint{URL: w.SourceURL()},
			Specs: []gitremote.PushSpec{{Ref: "refs/heads/x", Lease: c, LeaseSet: true}}})
		if err != nil || res["refs/heads/x"] != gitremote.OK || len(w.Refs(w.SourceURL())) != 0 {
			t.Fatalf("delete = %v, %v, refs %v", res, err, w.Refs(w.SourceURL()))
		}
	})
	t.Run("a push still works after a trim", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		c := w.Commit()
		w.Publish(w.SourceURL(), "refs/heads/x", c)
		s := w.Syncer()
		req := syncer.PushRequest{Repo: "r", Source: source(w, noCred), Remote: syncer.Endpoint{URL: w.RemoteURL()}, Specs: []gitremote.PushSpec{{Ref: "refs/heads/main", Commit: c}}}
		if _, err := s.Push(ctx, req); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Trim(ctx); err != nil {
			t.Fatal(err)
		}
		if res, err := s.Push(ctx, req); err != nil || res["refs/heads/main"].Outcome != gitremote.OK {
			t.Fatalf("push after a trim = %v, %v", res, err)
		}
	})
}
