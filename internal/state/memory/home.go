package memory

import (
	"context"
	"slices"
	"time"

	"go.majorcontext.com/ward/internal/home"
	"go.majorcontext.com/ward/internal/land"
)

type passed struct {
	home.Land
	at time.Time
}

func (s *Store) PassLand(_ context.Context, l home.Land) (home.Land, error) {
	defer s.lock()()
	if first, ok := s.passed[l.ID]; ok {
		return first.Land, nil
	}
	if slices.ContainsFunc(s.lands, func(have *land.Land) bool { return have.ID == l.ID }) {
		return home.Land{}, land.ErrIDInUse
	}
	now := s.now()
	s.passed[l.ID] = passed{l, now}
	s.auditKey(now, l.AuditEntry(now))
	return l, nil
}

func (s *Store) PassedLand(_ context.Context, id string) (home.Land, bool, error) {
	defer s.lock()()
	p, ok := s.passed[id]
	return p.Land, ok, nil
}
