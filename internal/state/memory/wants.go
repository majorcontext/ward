package memory

import (
	"context"
	"slices"
	"strings"
	"time"

	"go.majorcontext.com/ward/internal/mirror"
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

func (s *Store) requestWant(scope, kind, message string, tag int64, now time.Time) {
	s.wantVersion[scope]++
	if old := s.wants[[2]string{scope, kind}]; !old.Since.IsZero() {
		now = old.Since
	}
	s.wants[[2]string{scope, kind}] = mirror.Want{Scope: scope, Kind: kind, Version: s.wantVersion[scope], Message: message, Tag: tag, Since: now}
}

func (s *Store) clearWant(scope, kind string, version int64) {
	k := [2]string{scope, kind}
	if w, ok := s.wants[k]; ok && w.Version == version {
		delete(s.wants, k)
	}
}

func (s *Store) RequestWant(_ context.Context, scope, kind, message string, tag int64, now time.Time) error {
	defer s.lock()()
	s.requestWant(scope, kind, message, tag, now)
	return nil
}

func (s *Store) DeferWant(_ context.Context, scope, kind string, version int64, attempts int, next time.Time) error {
	defer s.lock()()
	k := [2]string{scope, kind}
	if w, ok := s.wants[k]; ok && w.Version == version || !ok && version == 0 {
		s.wants[k] = mirror.Want{Scope: scope, Kind: kind, Version: version, Attempts: attempts, NextAt: next, Message: w.Message, Tag: w.Tag, Since: w.Since}
	}
	return nil
}

func (s *Store) ClearWant(_ context.Context, scope, kind string, version int64) error {
	defer s.lock()()
	s.clearWant(scope, kind, version)
	return nil
}

func (s *Store) FinishReset(_ context.Context, id, cursor string, version int64, mirrors []string, now time.Time) error {
	defer s.lock()()
	s.service.SubscriptionID, s.service.EventsCursor = id, cursor
	clear(s.service.LastSeq)
	s.service.ResetEpoch++
	s.service.Events = mirror.EventsSubscription
	s.requestReconciles(mirrors, now)
	s.clearWant(mirror.ServiceScope, mirror.WantReset, version)
	return nil
}

func (s *Store) requestReconciles(mirrors []string, now time.Time) {
	for _, m := range mirrors {
		s.requestWant(m, mirror.WantReconcile, "", 0, now)
	}
}

func (s *Store) StartPolling(_ context.Context, mirrors []string, now time.Time) error {
	defer s.lock()()
	s.requestReconciles(mirrors, now)
	s.service.Events = mirror.EventsPoll
	clear(s.reads)
	delete(s.wants, [2]string{mirror.ServiceScope, mirror.WantCatchUp})
	delete(s.wants, [2]string{mirror.ServiceScope, mirror.WantReset})
	return nil
}

func (s *Store) ResetReads(_ context.Context, version int64) error {
	defer s.lock()()
	clear(s.reads)
	s.clearWant(mirror.ServiceScope, mirror.WantReset, version)
	return nil
}

func (s *Store) ReadCursor(_ context.Context, repo string) (string, error) {
	defer s.lock()()
	return s.reads[repo], nil
}

func (s *Store) StartRead(_ context.Context, repo, cursor string, mirrors []string, now time.Time) error {
	defer s.lock()()
	s.reads[repo] = cursor
	s.requestReconciles(mirrors, now)
	return nil
}

func (s *Store) RecordRead(_ context.Context, repo, from, to string) (bool, error) {
	defer s.lock()()
	if old, ok := s.reads[repo]; !ok || old != from {
		return false, nil
	}
	s.reads[repo] = to
	return true, nil
}

func (s *Store) MirrorEpoch(_ context.Context, name string) (int64, error) {
	defer s.lock()()
	return s.mirrorEpoch[name], nil
}

func (s *Store) FinishSeed(_ context.Context, name string, now time.Time) error {
	defer s.lock()()
	s.seeds[name] = "done"
	delete(s.wants, [2]string{name, mirror.WantSeed})
	s.requestWant(name, mirror.WantReconcile, "", 0, now)
	return nil
}
