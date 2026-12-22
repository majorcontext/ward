// Package devicekeytest holds the conformance suite of devicekey.Store and an in-memory Store that runs it.
package devicekeytest

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.majorcontext.com/motte/meta"

	"go.majorcontext.com/ward/internal/identity/devicekey"
)

// Run runs the suite on a new Store from newStore for each case.
func Run(t *testing.T, newStore func(t *testing.T) devicekey.Store) {
	t.Helper()
	ctx, at := context.Background(), time.Unix(2_000_000, 0).UTC()
	key := func(kid string, created time.Time) meta.Key {
		return meta.Key{Kid: kid, Principal: "dev@example.test", Public: []byte{1, 2}, Class: meta.KeyFile, Scopes: []string{"land"}, Repos: []string{"native:repo_A", "native:repo_B"}, CreatedAt: created}
	}
	t.Run("a key is stored once and listed oldest first with ties by kid", func(t *testing.T) {
		s := newStore(t)
		want := []meta.Key{key("dk_c", at), key("dk_a", at.Add(time.Second)), key("dk_b", at.Add(time.Second))}
		if err := errors.Join(s.CreateKey(ctx, want[2]), s.CreateKey(ctx, want[1]), s.CreateKey(ctx, want[0])); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateKey(ctx, key("dk_a", at)); !errors.Is(err, meta.ErrExists) {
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
	})
	t.Run("revoke keeps the first time, records an unknown agent key and refuses another unknown kid", func(t *testing.T) {
		s := newStore(t)
		if err := s.CreateKey(ctx, key("dk_a", at)); err != nil {
			t.Fatal(err)
		}
		const agent = "ak_00000000000000000000000000000009"
		for i, kid := range []string{"dk_a", agent, "dk_a", agent} {
			if err := s.RevokeKey(ctx, kid, at.Add(time.Duration(i+1)*time.Minute)); err != nil {
				t.Fatal(err)
			}
		}
		for _, kid := range []string{"dk_none", "ak_cut"} {
			if err := s.RevokeKey(ctx, kid, at); !errors.Is(err, meta.ErrNotFound) {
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
	})
}

// Mem is a Store in memory.
type Mem struct {
	mu   sync.Mutex
	keys []meta.Key
}

func (m *Mem) find(kid string) int {
	return slices.IndexFunc(m.keys, func(k meta.Key) bool { return k.Kid == kid })
}

func cloneKey(k meta.Key) meta.Key {
	k.Public, k.Scopes, k.Repos = slices.Clone(k.Public), slices.Clone(k.Scopes), slices.Clone(k.Repos)
	return k
}

func (m *Mem) CreateKey(_ context.Context, k meta.Key) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.find(k.Kid) >= 0 {
		return meta.ErrExists
	}
	m.keys = append(m.keys, cloneKey(k))
	return nil
}

func (m *Mem) Keys(context.Context) ([]meta.Key, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]meta.Key, len(m.keys))
	for i, k := range m.keys {
		out[i] = cloneKey(k)
	}
	slices.SortFunc(out, func(a, b meta.Key) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.Kid, b.Kid)
	})
	return out, nil
}

func (m *Mem) RevokeKey(_ context.Context, kid string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := m.find(kid)
	switch {
	case i < 0 && !meta.IsAgentKid(kid):
		return meta.ErrNotFound
	case i < 0:
		m.keys = append(m.keys, meta.Key{Kid: kid, Class: meta.KeyAgent, CreatedAt: at, RevokedAt: at})
	case m.keys[i].RevokedAt.IsZero():
		m.keys[i].RevokedAt = at
	}
	return nil
}
