// Package memory is a checkoutput.Store in memory.
package memory

import (
	"bytes"
	"context"
	"slices"
	"sync"
	"time"

	"go.majorcontext.com/ward/internal/checkoutput"
)

type entry struct {
	id  string
	out checkoutput.Output
	at  time.Time
}

type Store struct {
	budget int64
	now    func() time.Time
	mu     sync.Mutex
	// entries are in the order in which they were stored.
	entries []entry
}

var _ checkoutput.Store = (*Store)(nil)

// New returns a store that keeps at most budget bytes of text.
func New(budget int64, now func() time.Time) *Store { return &Store{budget: budget, now: now} }

func (s *Store) find(id string) int {
	return slices.IndexFunc(s.entries, func(e entry) bool { return e.id == id })
}

func (s *Store) Put(_ context.Context, id string, out checkoutput.Output) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if int64(len(out.Text)) > s.budget {
		return checkoutput.ErrNoRoom
	}
	if i := s.find(id); i >= 0 {
		s.entries = slices.Delete(s.entries, i, i+1)
	}
	out.Text = bytes.Clone(out.Text)
	s.entries = append(s.entries, entry{id, out, s.now()})
	var used int64
	for _, e := range s.entries {
		used += int64(len(e.out.Text))
	}
	for used > s.budget {
		used -= int64(len(s.entries[0].out.Text))
		s.entries = slices.Delete(s.entries, 0, 1)
	}
	return nil
}

func (s *Store) Get(_ context.Context, id string) (checkoutput.Output, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.find(id)
	if i < 0 {
		return checkoutput.Output{}, false, nil
	}
	out := s.entries[i].out
	out.Text = bytes.Clone(out.Text)
	return out, true, nil
}

func (s *Store) Has(_ context.Context, id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.find(id) >= 0, nil
}

func (s *Store) Prune(_ context.Context, before time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.entries)
	s.entries = slices.DeleteFunc(s.entries, func(e entry) bool { return e.at.Before(before) })
	return int64(n - len(s.entries)), nil
}
