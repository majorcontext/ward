package memory

import (
	"cmp"
	"context"
	"slices"
	"time"

	"go.majorcontext.com/motte/meta"
)

func cloneKey(k meta.Key) meta.Key {
	k.Public, k.Scopes, k.Repos = slices.Clone(k.Public), slices.Clone(k.Scopes), slices.Clone(k.Repos)
	return k
}

func (s *Store) findKey(kid string) int {
	return slices.IndexFunc(s.keys, func(k meta.Key) bool { return k.Kid == kid })
}

func (s *Store) auditKey(at time.Time, e meta.AuditEntry) {
	e.At = at
	s.audit = append(s.audit, e)
}

func (s *Store) CreateKey(_ context.Context, k meta.Key, actor meta.Actor) error {
	defer s.lock()()
	if s.findKey(k.Kid) >= 0 {
		return meta.ErrExists
	}
	s.keys = append(s.keys, cloneKey(k))
	s.auditKey(k.CreatedAt, meta.KeyAudit(meta.KeyAddRoute, meta.KeyAdded, k.Kid, actor))
	return nil
}

func (s *Store) Keys(context.Context) ([]meta.Key, error) {
	defer s.lock()()
	out := make([]meta.Key, len(s.keys))
	for i, k := range s.keys {
		out[i] = cloneKey(k)
	}
	slices.SortFunc(out, func(a, b meta.Key) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.Kid, b.Kid))
	})
	return out, nil
}

func (s *Store) RevokeKey(_ context.Context, kid string, at time.Time, actor meta.Actor) error {
	defer s.lock()()
	i := s.findKey(kid)
	switch {
	case i < 0 && !meta.IsAgentKid(kid):
		return meta.ErrNotFound
	case i < 0:
		s.keys = append(s.keys, meta.Key{Kid: kid, Class: meta.KeyAgent, CreatedAt: at, RevokedAt: at})
	case s.keys[i].RevokedAt.IsZero():
		s.keys[i].RevokedAt = at
	}
	s.auditKey(at, meta.KeyAudit(meta.KeyRevokeRoute, meta.KeyRevoked, kid, actor))
	return nil
}
