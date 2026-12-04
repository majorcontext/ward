package memory

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/majorcontext/ward/internal/mirror"
)

func (s *Store) Wants(context.Context) ([]mirror.Want, error) {
	defer s.lock()()
	out := make([]mirror.Want, 0, len(s.wants))
	for _, w := range s.wants {
		out = append(out, w)
	}
	slices.SortFunc(out, func(a, b mirror.Want) int {
		return strings.Compare(a.Scope+"\x00"+a.Kind, b.Scope+"\x00"+b.Kind)
	})
	return out, nil
}

func (s *Store) requestWant(scope, kind, message string, tag int64) {
	s.wantVersion[scope]++
	s.wants[[2]string{scope, kind}] = mirror.Want{Scope: scope, Kind: kind, Version: s.wantVersion[scope], Message: message, Tag: tag}
}

func (s *Store) clearWant(scope, kind string, version int64) {
	k := [2]string{scope, kind}
	if w, ok := s.wants[k]; ok && w.Version == version {
		delete(s.wants, k)
	}
}

func (s *Store) RequestWant(_ context.Context, scope, kind, message string, tag int64) error {
	defer s.lock()()
	s.requestWant(scope, kind, message, tag)
	return nil
}

func (s *Store) DeferWant(_ context.Context, scope, kind string, version int64, attempts int, next time.Time) error {
	defer s.lock()()
	k := [2]string{scope, kind}
	if w, ok := s.wants[k]; ok && w.Version == version || !ok && version == 0 {
		s.wants[k] = mirror.Want{Scope: scope, Kind: kind, Version: version, Attempts: attempts, NextAt: next, Message: w.Message, Tag: w.Tag}
	}
	return nil
}

func (s *Store) ClearWant(_ context.Context, scope, kind string, version int64) error {
	defer s.lock()()
	s.clearWant(scope, kind, version)
	return nil
}

func (s *Store) FinishReset(_ context.Context, id, cursor string, version int64) error {
	defer s.lock()()
	s.service.SubscriptionID, s.service.EventsCursor = id, cursor
	clear(s.service.LastSeq)
	s.service.ResetEpoch++
	s.clearWant(mirror.ServiceScope, mirror.WantReset, version)
	return nil
}

func (s *Store) MirrorEpoch(_ context.Context, name string) (int64, error) {
	defer s.lock()()
	return s.mirrorEpoch[name], nil
}

func (s *Store) FinishSeed(_ context.Context, name string) error {
	defer s.lock()()
	s.seeds[name] = "done"
	delete(s.wants, [2]string{name, mirror.WantSeed})
	s.requestWant(name, mirror.WantReconcile, "", 0)
	return nil
}
