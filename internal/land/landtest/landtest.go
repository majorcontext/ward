// Package landtest is the conformance suite of land.Store.
package landtest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"go.majorcontext.com/motte/meta"

	"go.majorcontext.com/ward/internal/audit"
	"go.majorcontext.com/ward/internal/land"
	"go.majorcontext.com/ward/wardapi"
)

func ids(ls []land.Land) []string {
	var out []string
	for _, l := range ls {
		out = append(out, l.ID)
	}
	return out
}

// Store is a store of lands, the keys that made them and the trail of the lands that ended.
type Store interface {
	land.Store
	audit.Store
	CreateKey(ctx context.Context, k meta.Key, actor meta.Actor) error
	RevokeKey(ctx context.Context, kid string, at time.Time, actor meta.Actor) error
}

// Run runs the suite on a new Store from newStore for each case.
func Run(t *testing.T, newStore func(t *testing.T) Store) {
	ctx := context.Background()
	mk := func(id, repo, ref string) land.Land {
		return land.Land{ID: id, Repo: repo, Ref: ref, Branch: "b", State: land.Queued, Checks: []land.CheckState{{Name: "static"}}}
	}
	t.Run("a land is stored whole and found by ID", func(t *testing.T) {
		s := newStore(t)
		in := mk("l1", "r", "main")
		in.Error = &land.Error{Code: land.CodeStale, Message: "m"}
		in.Call = &land.Call{Base: "x", Head: "y", BranchGen: 3}
		if err := s.InsertLand(ctx, in, 1); err != nil {
			t.Fatal(err)
		}
		got, ok, err := s.Land(ctx, "l1")
		if err != nil || !ok || !reflect.DeepEqual(got, in) {
			t.Fatalf("land = %+v, %v, %v; want %+v", got, ok, err, in)
		}
		got.Checks[0].State = "pass"
		got.Error.Details = map[string]any{"x": 1}
		in.Checks[0].Name = "changed"
		if again, _, _ := s.Land(ctx, "l1"); again.Checks[0].State != "" || again.Checks[0].Name != "static" || again.Error.Details != nil {
			t.Fatalf("a caller changed the stored land: %+v", again)
		}
		in.Checks[0].Name = "static"
		if _, ok, err := s.Land(ctx, "nope"); err != nil || ok {
			t.Fatalf("unknown land: %v, %v", ok, err)
		}
		if err := s.InsertLand(ctx, in, 1); err == nil {
			t.Fatal("a second insert of one ID succeeded")
		}
	})
	t.Run("the queue of a key keeps insertion order and drops ended lands", func(t *testing.T) {
		s := newStore(t)
		for _, l := range []land.Land{mk("a", "r", "main"), mk("b", "r", "main"), mk("c", "r", "dev"), mk("d", "r", "main")} {
			if err := s.InsertLand(ctx, l, 1); err != nil {
				t.Fatal(err)
			}
		}
		next := func(n int) []string {
			ls, err := s.NextLands(ctx, land.Key{Repo: "r", Ref: "main"}, n)
			if err != nil {
				t.Fatal(err)
			}
			return ids(ls)
		}
		before := func(when string, want map[string]int) {
			t.Helper()
			for id, n := range want {
				if got, err := s.LandsBefore(ctx, id); err != nil || got != n {
					t.Errorf("%s: lands before %s = %d, %v, want %d", when, id, got, err, n)
				}
			}
		}
		before("all open", map[string]int{"a": 0, "b": 1, "c": 0, "d": 2, "nope": 0})
		if got := next(10); !slices.Equal(got, []string{"a", "b", "d"}) {
			t.Fatalf("queue = %v", got)
		}
		if got := next(2); !slices.Equal(got, []string{"a", "b"}) {
			t.Fatalf("limited queue = %v", got)
		}
		a, _, _ := s.Land(ctx, "a")
		a.State = land.Landed
		if err := s.SaveLands(ctx, a); err != nil {
			t.Fatal(err)
		}
		if got := next(10); !slices.Equal(got, []string{"b", "d"}) {
			t.Fatalf("queue after a landed = %v", got)
		}
		before("after a landed", map[string]int{"b": 0, "d": 1})
		b, _, _ := s.Land(ctx, "b")
		b.State, b.Attempt = land.Checking, 2
		if err := s.SaveLands(ctx, b); err != nil {
			t.Fatal(err)
		}
		if got, _, _ := s.Land(ctx, "b"); got.Attempt != 2 || got.State != land.Checking {
			t.Fatalf("saved land = %+v", got)
		}
	})
	t.Run("save lands writes every land that it is given", func(t *testing.T) {
		s := newStore(t)
		for _, l := range []land.Land{mk("a", "r", "main"), mk("b", "r", "main")} {
			if err := s.InsertLand(ctx, l, 1); err != nil {
				t.Fatal(err)
			}
		}
		a, _, _ := s.Land(ctx, "a")
		b, _, _ := s.Land(ctx, "b")
		a.State, b.State = land.Failed, land.Checking
		if err := s.SaveLands(ctx, a, b); err != nil {
			t.Fatal(err)
		}
		ga, _, _ := s.Land(ctx, "a")
		gb, _, _ := s.Land(ctx, "b")
		if ga.State != land.Failed || gb.State != land.Checking {
			t.Fatalf("a = %v, b = %v after one save of both", ga.State, gb.State)
		}
	})
	t.Run("save lands changes none of the lands when one cannot be stored", func(t *testing.T) {
		s := newStore(t)
		for _, id := range []string{"a", "b"} {
			if err := s.InsertLand(ctx, mk(id, "r", "main"), 1); err != nil {
				t.Fatal(err)
			}
		}
		a, _, _ := s.Land(ctx, "a")
		b, _, _ := s.Land(ctx, "b")
		a.State, b.State = land.Failed, land.Failed
		b.Error = &land.Error{Details: map[string]any{"x": make(chan int)}}
		if err := s.SaveLands(ctx, a, b); err == nil {
			t.Fatal("save lands stored a land that cannot be encoded")
		}
		if got, _, _ := s.Land(ctx, "a"); got.State == land.Failed {
			t.Fatal("the first land changed although the second failed")
		}
	})
	t.Run("the first save that ends a land writes one audit row with its actor and its result", func(t *testing.T) {
		s := newStore(t)
		by := meta.Actor{Principal: "dev@example.test", Device: "dk_1", Agent: "ak_1", Label: "bot", Class: meta.KeyEnclave}
		a, b, old, never := mk("a", "r", "main"), mk("b", "r", "main"), mk("old", "r", "main"), mk("never", "r", "main")
		a.Actor, b.Actor, never.State = by, by, land.Landed
		for _, l := range []land.Land{a, b, old} {
			if err := s.InsertLand(ctx, l, 1); err != nil {
				t.Fatal(err)
			}
		}
		a.State = land.Checking
		if err := s.SaveLands(ctx, a, b); err != nil {
			t.Fatal(err)
		}
		a.State, b.State, b.Error, old.State = land.Landed, land.Failed, &land.Error{Code: land.CodeConflict}, land.Landed
		if err := errors.Join(s.SaveLands(ctx, a, b), s.SaveLands(ctx, a, b), s.SaveLands(ctx, old), s.SaveLands(ctx, never)); err != nil {
			t.Fatal(err)
		}
		b.Error = &land.Error{Details: map[string]any{"x": make(chan int)}}
		if err := s.SaveLands(ctx, a, b); err == nil {
			t.Fatal("save lands stored a land that cannot be encoded")
		}
		rows, _, err := s.Audit(ctx, meta.AuditFilter{Repo: "r"}, "", 0)
		got := map[string]meta.Actor{}
		for _, e := range rows {
			if e.ID == "" || e.At.IsZero() || e.Route != "land" || e.Ref != "main" || e.RequestID != "" {
				t.Errorf("audit row = %+v", e)
			}
			got[e.Result+" "+e.Actor.Principal] = e.Actor
		}
		want := map[string]meta.Actor{"landed dev@example.test": by, "land_conflict dev@example.test": by, "landed ": {}}
		if err != nil || len(rows) != 3 || !reflect.DeepEqual(got, want) {
			t.Fatalf("audit = %+v, %v, want %+v: one row for each land that ended", rows, err, want)
		}
	})
	t.Run("a canceled land and a land of a revoked key are stopped until they end and never begin the final call", func(t *testing.T) {
		s := newStore(t)
		by, at := meta.Actor{Principal: "operator"}, time.UnixMicro(1e15).UTC()
		agent := "ak_" + strings.Repeat("0", 32)
		landing, canceled, device, ofAgent, fine, other := mk("landing", "r", "main"), mk("canceled", "r", "main"), mk("device", "r", "main"), mk("agent", "r", "main"), mk("fine", "r", "main"), mk("other", "r", "next")
		landing.State, landing.Actor.Device = land.Landing, "dk_1"
		device.Actor.Device, ofAgent.Actor.Device, ofAgent.Actor.Agent, fine.Actor.Device = "dk_1", "dk_2", agent, "dk_2"
		for _, l := range []land.Land{landing, canceled, device, ofAgent, fine, other} {
			if err := s.InsertLand(ctx, l, 9); err != nil {
				t.Fatal(err)
			}
		}
		if err := errors.Join(s.CreateKey(ctx, meta.Key{Kid: "dk_1", Class: meta.KeyFile, CreatedAt: at}, by), s.CreateKey(ctx, meta.Key{Kid: "dk_2", Class: meta.KeyFile, CreatedAt: at}, by),
			s.RevokeKey(ctx, "dk_1", at, by), s.RevokeKey(ctx, agent, at, by)); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if l, ok, err := s.CancelLand(ctx, "canceled", by); err != nil || !ok || l.ID != "canceled" || l.State != land.Queued {
				t.Fatalf("cancel = %+v, %v, %v", l, ok, err)
			}
		}
		if _, ok, err := s.CancelLand(ctx, "absent", by); ok || err != nil {
			t.Fatalf("cancel of an unknown land = %v, %v", ok, err)
		}
		stopped := func() map[string]wardapi.Code {
			ls, err := s.StoppedLands(ctx, land.Key{Repo: "r", Ref: "main"})
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]wardapi.Code{}
			for _, l := range ls {
				got[l.Land.ID] = l.Code
			}
			return got
		}
		if got, want := stopped(), (map[string]wardapi.Code{"canceled": land.CodeCanceled, "device": land.CodeKeyRevoked, "agent": land.CodeKeyRevoked}); !reflect.DeepEqual(got, want) {
			t.Fatalf("stopped = %v, want %v", got, want)
		}
		begin := func(l land.Land) error { l.State = land.Landing; return s.SaveLands(ctx, l) }
		for _, l := range []land.Land{canceled, device, ofAgent} {
			if err := begin(l); !errors.Is(err, land.ErrStopped) {
				t.Errorf("the final call of %s = %v, want ErrStopped", l.ID, err)
			}
			if got, _, err := s.Land(ctx, l.ID); err != nil || got.State != land.Queued {
				t.Errorf("%s = %+v, %v after a refused save", l.ID, got, err)
			}
		}
		if err := errors.Join(begin(landing), begin(fine), begin(other)); err != nil {
			t.Fatalf("save of a land that already began the call, and of lands that nothing stops = %v", err)
		}
		canceled.State, canceled.Error = land.Failed, &land.Error{Code: land.CodeCanceled}
		if err := s.SaveLands(ctx, canceled); err != nil {
			t.Fatal(err)
		}
		if got := stopped(); len(got) != 2 || got["canceled"] != "" {
			t.Fatalf("stopped = %v after the end of a land", got)
		}
		if l, ok, err := s.CancelLand(ctx, "canceled", by); err != nil || !ok || l.State != land.Failed {
			t.Fatalf("cancel of an ended land = %+v, %v, %v", l, ok, err)
		}
		rows, _, err := s.Audit(ctx, meta.AuditFilter{Principal: "operator", Repo: "r"}, "", 0)
		if err != nil || len(rows) != 1 || rows[0].Route != land.CancelAuditRoute || rows[0].Ref != "main" || rows[0].Result != "canceled" || rows[0].ID == "" || rows[0].At.IsZero() {
			t.Fatalf("audit = %+v, %v, want one row for the first cancel", rows, err)
		}
	})
	t.Run("save lands refuses lands of two queue keys and changes none", func(t *testing.T) {
		s := newStore(t)
		_ = s.InsertLand(ctx, mk("a", "r", "main"), 1)
		_ = s.InsertLand(ctx, mk("b", "r", "dev"), 1)
		a, _, _ := s.Land(ctx, "a")
		b, _, _ := s.Land(ctx, "b")
		a.State, b.State = land.Failed, land.Failed
		if err := s.SaveLands(ctx, a, b); !errors.Is(err, land.ErrBatchKeys) {
			t.Fatalf("save of two keys: err = %v, want ErrBatchKeys", err)
		}
		if got, _, _ := s.Land(ctx, "a"); got.State == land.Failed {
			t.Fatal("a land changed although the batch was refused")
		}
	})
	t.Run("save lands refuses a land that changes its queue key and changes none", func(t *testing.T) {
		s := newStore(t)
		_ = s.InsertLand(ctx, mk("a", "r", "dev"), 1)
		_ = s.InsertLand(ctx, mk("b", "r", "main"), 1)
		a, _, _ := s.Land(ctx, "a")
		b, _, _ := s.Land(ctx, "b")
		a.State, b.Ref = land.Failed, "dev"
		if err := s.SaveLands(ctx, a, b); !errors.Is(err, land.ErrKeyChanged) {
			t.Fatalf("save under another ref: err = %v, want ErrKeyChanged", err)
		}
		if got, _, _ := s.Land(ctx, "a"); got.State == land.Failed {
			t.Fatal("the land with its own key changed although the batch was refused")
		}
		if next, _ := s.NextLands(ctx, land.Key{Repo: "r", Ref: "main"}, 10); len(next) != 1 || next[0].Ref != "main" {
			t.Fatalf("queue of main = %v, want the land of main", ids(next))
		}
	})
	t.Run("an owner has at most maxOpen lands of a repository that have not ended, and five times as many in all", func(t *testing.T) {
		s := newStore(t)
		add := func(id, owner, ref string) (land.Land, error) {
			l := mk(id, "r", ref)
			l.Owner = owner
			return l, s.InsertLand(ctx, l, 2)
		}
		first, err := add("a", "k1", "main")
		if _, err2 := add("b", "k1", "dev"); err != nil || err2 != nil {
			t.Fatal(err, err2)
		}
		if _, err := add("c", "k1", "main"); !errors.Is(err, land.ErrTooManyOpen) {
			t.Fatalf("a land over the limit: %v", err)
		}
		if _, ok, _ := s.Land(ctx, "c"); ok {
			t.Fatal("the refused land is in the store")
		}
		if _, err := add("d", "k2", "main"); err != nil {
			t.Fatalf("a land of another owner: %v", err)
		}
		first.State = land.Failed
		if err := s.SaveLands(ctx, first); err != nil {
			t.Fatal(err)
		}
		if _, err := add("c", "k1", "main"); err != nil {
			t.Fatalf("a land after one ended: %v", err)
		}
		for i := range 2*land.OwnerOpenFactor - 1 {
			l := mk(fmt.Sprint("other-", i), fmt.Sprint("r", i/2), "main")
			l.Owner = "k1"
			if err := s.InsertLand(ctx, l, 2); (err != nil) != (i == 2*land.OwnerOpenFactor-2) || err != nil && !errors.Is(err, land.ErrTooManyOpen) {
				t.Fatalf("land %d of the owner in another repository: %v", i+3, err)
			}
		}
	})
	t.Run("unfinished keys list each key with a land that has not ended", func(t *testing.T) {
		s := newStore(t)
		for _, l := range []land.Land{mk("a", "r", "main"), mk("b", "r", "main"), mk("c", "r", "dev")} {
			if err := s.InsertLand(ctx, l, 1); err != nil {
				t.Fatal(err)
			}
		}
		c, _, _ := s.Land(ctx, "c")
		c.State = land.Failed
		if err := s.SaveLands(ctx, c); err != nil {
			t.Fatal(err)
		}
		got, err := s.UnfinishedKeys(ctx)
		if err != nil || !reflect.DeepEqual(got, []land.Key{{Repo: "r", Ref: "main"}}) {
			t.Fatalf("keys = %v, %v", got, err)
		}
	})
	t.Run("the last ended land of a branch is the newest one of its key that ended", func(t *testing.T) {
		s := newStore(t)
		other := mk("x", "r", "main")
		other.Branch = "c"
		ls := []land.Land{mk("a", "r", "main"), mk("b", "r", "main"), mk("d", "r", "dev"), other, mk("open", "r", "main")}
		for i, l := range ls {
			if err := s.InsertLand(ctx, l, 1); err != nil {
				t.Fatal(err)
			}
			if l.ID != "open" {
				ls[i].State = land.Landed
				if err := s.SaveLands(ctx, ls[i]); err != nil {
					t.Fatal(err)
				}
			}
		}
		got, at, ok, err := s.LastEndedLand(ctx, land.Key{Repo: "r", Ref: "main"}, "b")
		if err != nil || !ok || got.ID != "b" || got.State != land.Landed || at.IsZero() {
			t.Fatalf("last ended land = %s %s %v %v, want b", got.ID, at, ok, err)
		}
		if _, _, ok, err := s.LastEndedLand(ctx, land.Key{Repo: "r", Ref: "main"}, "none"); ok || err != nil {
			t.Fatalf("a branch with no land: %v %v", ok, err)
		}
	})
	t.Run("a list of lands is newest first, filtered and paged by sequence", func(t *testing.T) {
		s := newStore(t)
		done := mk("b", "r", "main")
		for _, l := range []land.Land{mk("a", "r", "main"), done, mk("c", "r", "dev"), mk("x", "q", "main")} {
			if err := s.InsertLand(ctx, l, 1); err != nil {
				t.Fatal(err)
			}
		}
		done.State = land.Landed
		if err := s.SaveLands(ctx, done); err != nil {
			t.Fatal(err)
		}
		all, err := s.ListLands(ctx, land.ListFilter{Repo: "r"}, 0, 10)
		if err != nil || len(all) != 3 || all[0].Land.ID != "c" || all[1].Land.ID != "b" || all[2].Land.ID != "a" || all[1].Land.State != land.Landed {
			t.Fatalf("lands of r = %+v, %v", all, err)
		}
		if next, _ := s.ListLands(ctx, land.ListFilter{Repo: "r"}, all[0].Seq, 1); len(next) != 1 || next[0].Land.ID != "b" {
			t.Fatalf("page after c = %+v", next)
		}
		if got, _ := s.ListLands(ctx, land.ListFilter{Repo: "r", Ref: "main", State: land.Queued}, 0, 10); len(got) != 1 || got[0].Land.ID != "a" {
			t.Fatalf("queued lands of main = %+v", got)
		}
		if one, _, _ := s.Land(ctx, "b"); one.EndedAt.IsZero() || !one.EndedAt.Equal(all[1].Land.EndedAt) || !all[0].Land.EndedAt.IsZero() {
			t.Fatalf("end of b = %v and %v, end of c = %v", one.EndedAt, all[1].Land.EndedAt, all[0].Land.EndedAt)
		}
		for after, want := range map[string]string{"": "b a", "b": "a", "a": "", "c": "", "x": "", "none": ""} {
			got, err := s.ListLands(ctx, land.ListFilter{Repo: "r", Refs: []string{"main"}, After: after}, 0, 10)
			var have []land.Land
			for _, l := range got {
				have = append(have, l.Land)
			}
			if err != nil || strings.Join(ids(have), " ") != want {
				t.Errorf("lands of main after %q = %v, %v, want %q", after, ids(have), err, want)
			}
		}
		if got, _ := s.ListLands(ctx, land.ListFilter{Repo: "r", Refs: []string{}}, 0, 10); len(got) != 0 {
			t.Fatalf("lands of no ref = %+v", got)
		}
	})
}
