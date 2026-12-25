// Package devicekeytest is the conformance suite of devicekey.Store.
package devicekeytest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"go.majorcontext.com/motte/meta"

	"go.majorcontext.com/ward/internal/audit"
	"go.majorcontext.com/ward/internal/identity/devicekey"
)

// Store is a registry and the trail of its changes.
type Store interface {
	devicekey.Store
	audit.Store
}

// Run runs the suite on a new Store from newStore for each case.
func Run(t *testing.T, newStore func(t *testing.T) Store) {
	t.Helper()
	ctx, at, op := context.Background(), time.Unix(2_000_000, 0).UTC(), meta.Actor{Principal: "ops@example.test"}
	key := func(kid string, created time.Time) meta.Key {
		return meta.Key{Kid: kid, Principal: "dev@example.test", Public: []byte{1, 2}, Class: meta.KeyFile, Scopes: []string{"land"}, Repos: []string{"native:repo_A", "native:repo_B"}, CreatedAt: created}
	}
	t.Run("a key is stored once and listed oldest first with ties by kid", func(t *testing.T) {
		s := newStore(t)
		want := []meta.Key{key("dk_c", at), key("dk_a", at.Add(time.Second)), key("dk_b", at.Add(time.Second))}
		if err := errors.Join(s.CreateKey(ctx, want[2], op), s.CreateKey(ctx, want[1], op), s.CreateKey(ctx, want[0], op)); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateKey(ctx, key("dk_a", at), op); !errors.Is(err, meta.ErrExists) {
			t.Errorf("a repeat of a kid: err = %v, want ErrExists", err)
		}
		got, err := s.Keys(ctx)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("keys = %+v, %v, want %+v", got, err, want)
		}
		got[0].Repos[0] = "changed by the reader"
		if again, err := s.Keys(ctx); err != nil || !reflect.DeepEqual(again, want) {
			t.Errorf("keys after a reader changed its copy = %+v, %v, want %+v", again, err, want)
		}
		if rows, _, err := s.Audit(ctx, meta.AuditFilter{}, "", 0); err != nil || len(rows) != 3 {
			t.Errorf("audit = %+v, %v, want one row for each key that was stored and none for the repeat", rows, err)
		}
	})
	t.Run("revoke keeps the first time, records an unknown agent key and refuses another unknown kid", func(t *testing.T) {
		s := newStore(t)
		if err := s.CreateKey(ctx, key("dk_a", at), op); err != nil {
			t.Fatal(err)
		}
		const agent = "ak_00000000000000000000000000000009"
		for i, kid := range []string{"dk_a", agent, "dk_a", agent} {
			if err := s.RevokeKey(ctx, kid, at.Add(time.Duration(i+1)*time.Minute), op); err != nil {
				t.Fatal(err)
			}
		}
		for _, kid := range []string{"dk_none", "ak_cut"} {
			if err := s.RevokeKey(ctx, kid, at, op); !errors.Is(err, meta.ErrNotFound) {
				t.Errorf("revoke of %s: err = %v, want ErrNotFound", kid, err)
			}
		}
		got, err := s.Keys(ctx)
		if err != nil || len(got) != 2 || !got[0].RevokedAt.Equal(at.Add(time.Minute)) || !got[1].RevokedAt.Equal(at.Add(2*time.Minute)) {
			t.Fatalf("keys = %+v, %v, want both revoked at the first time", got, err)
		}
		if a := got[1]; a.Kid != agent || a.Class != meta.KeyAgent || a.Principal != "" || len(a.Public) != 0 {
			t.Errorf("agent row = %+v, want the class agent with no principal and no key", a)
		}
		rows, _, err := s.Audit(ctx, meta.AuditFilter{}, "", 0)
		var changes []string
		for _, e := range rows {
			if e.Actor != op || e.ID == "" || e.Repo != "" {
				t.Errorf("audit row = %+v, want an ID, no repository and the actor of the change", e)
			}
			changes = append(changes, fmt.Sprint(e.Route, " ", e.Ref, " ", e.Result, " ", e.At.Sub(at)))
		}
		if want := []string{"key-revoke " + agent + " revoked 4m0s", "key-revoke dk_a revoked 3m0s", "key-revoke " + agent + " revoked 2m0s", "key-revoke dk_a revoked 1m0s", "key-add dk_a added 0s"}; err != nil || !reflect.DeepEqual(changes, want) {
			t.Errorf("audit = %q, %v, want one row for each change and none for a refused one: %q", changes, err, want)
		}
	})
	t.Run("the repositories of an active key of a server change and no other key changes", func(t *testing.T) {
		s, server, repos := newStore(t), key("sk_a", at), []string{"native:repo_C"}
		server.Class = meta.KeyServer
		if err := errors.Join(s.CreateKey(ctx, key("dk_a", at), op), s.CreateKey(ctx, server, op), s.SetKeyRepos(ctx, "sk_a", repos, at.Add(time.Minute), op)); err != nil {
			t.Fatal(err)
		}
		server.Repos = []string{"native:repo_C"}
		repos[0] = "changed by the caller"
		if got, ok, err := s.ServerKey(ctx, "sk_a"); err != nil || !ok || !reflect.DeepEqual(got, server) {
			t.Errorf("server key = %+v, %v, %v, want %+v", got, ok, err, server)
		}
		if err := s.RevokeKey(ctx, "sk_a", at.Add(time.Hour), op); err != nil {
			t.Fatal(err)
		}
		for _, kid := range []string{"sk_a", "sk_none", "dk_a"} {
			if err := s.SetKeyRepos(ctx, kid, repos, at, op); !errors.Is(err, meta.ErrNotFound) {
				t.Errorf("repositories of %s: err = %v, want ErrNotFound", kid, err)
			}
			if got, ok, err := s.ServerKey(ctx, kid); ok || err != nil {
				t.Errorf("server key %s = %+v, %v, want none", kid, got, err)
			}
		}
		rows, _, err := s.Audit(ctx, meta.AuditFilter{}, "", 0)
		if err != nil || len(rows) != 4 || rows[1].Route != "key-repos" || rows[1].Ref != "sk_a" || rows[1].Actor != op {
			t.Errorf("audit = %+v, %v, want one row key-repos between the adds and the revoke", rows, err)
		}
	})
}
