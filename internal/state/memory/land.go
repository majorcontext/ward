package memory

import (
	"context"
	"errors"
	"slices"
	"time"

	"go.majorcontext.com/motte/meta"

	"go.majorcontext.com/ward/internal/land"
	"go.majorcontext.com/ward/wardapi"
)

func (s *Store) InsertLand(_ context.Context, l land.Land, maxOpen int) error {
	defer s.lock()()
	if _, ok := s.passed[l.ID]; ok {
		return land.ErrIDInUse
	}
	open, inRepo := 0, 0
	for _, have := range s.lands {
		if have.ID == l.ID {
			return errors.New("memory: duplicate land id")
		}
		if have.Owner == l.Owner && !have.State.Ended() {
			open++
			if have.Repo == l.Repo {
				inRepo++
			}
		}
	}
	if l.Owner != "" && (inRepo >= maxOpen || open >= maxOpen*land.OwnerOpenFactor) {
		return land.ErrTooManyOpen
	}
	c := clone(l)
	s.lands = append(s.lands, &c)
	s.stamp("land:" + l.ID)
	return nil
}

func (s *Store) Land(_ context.Context, id string) (land.Land, bool, error) {
	defer s.lock()()
	for _, l := range s.lands {
		if l.ID == id {
			return s.whole(l), true, nil
		}
	}
	return land.Land{}, false, nil
}

func (s *Store) whole(l *land.Land) land.Land {
	c := clone(*l)
	c.EndedAt = s.endedAt[l.ID]
	return c
}

func (s *Store) NextLands(_ context.Context, key land.Key, n int) ([]land.Land, error) {
	defer s.lock()()
	var out []land.Land
	for _, l := range s.lands {
		if len(out) < n && l.Repo == key.Repo && l.Ref == key.Ref && !l.State.Ended() {
			out = append(out, clone(*l))
		}
	}
	return out, nil
}

func (s *Store) LandsBefore(_ context.Context, id string) (int, error) {
	defer s.lock()()
	i := slices.IndexFunc(s.lands, func(l *land.Land) bool { return l.ID == id })
	n := 0
	for _, l := range s.lands[:max(i, 0)] {
		if l.Repo == s.lands[i].Repo && l.Ref == s.lands[i].Ref && !l.State.Ended() {
			n++
		}
	}
	return n, nil
}

func (s *Store) SaveLands(_ context.Context, ls ...land.Land) error {
	defer s.lock()()
	if err := land.CheckBatch(ls); err != nil {
		return err
	}
	cs := make([]land.Land, len(ls))
	for i, l := range ls {
		for _, have := range s.lands {
			if have.ID == l.ID && (have.Repo != l.Repo || have.Ref != l.Ref) {
				return land.ErrKeyChanged
			}
		}
		if l.State == land.Landing && slices.ContainsFunc(s.lands, func(have *land.Land) bool { return have.ID == l.ID && s.stopped(have) != "" }) {
			return land.ErrStopped
		}
		c, err := tryClone(l)
		if err != nil {
			return err
		}
		cs[i] = c
	}
	for _, l := range cs {
		for _, have := range s.lands {
			if have.ID == l.ID {
				if l.State.Ended() && !have.State.Ended() {
					now := s.now()
					s.endedAt[l.ID] = now
					s.audit = append(s.audit, l.AuditEntry(now))
				}
				*have = l
			}
		}
	}
	return nil
}

// stopped returns the code of the end of a stopped land, or the empty code.
func (s *Store) stopped(l *land.Land) wardapi.Code {
	switch {
	case l.State != land.Queued && l.State != land.Checking:
	case s.canceled[l.ID]:
		return land.CodeCanceled
	case slices.ContainsFunc(s.keys, func(k meta.Key) bool {
		return !k.RevokedAt.IsZero() && (k.Kid == l.Actor.Device || k.Kid == l.Actor.Agent)
	}):
		return land.CodeKeyRevoked
	}
	return ""
}

func (s *Store) CancelLand(_ context.Context, id string, by meta.Actor) (land.Land, bool, error) {
	defer s.lock()()
	i := slices.IndexFunc(s.lands, func(l *land.Land) bool { return l.ID == id })
	if i < 0 {
		return land.Land{}, false, nil
	}
	l := s.lands[i]
	if !l.State.Ended() && !s.canceled[id] {
		s.canceled[id] = true
		s.audit = append(s.audit, land.CancelAudit(*l, s.now(), by))
	}
	return clone(*l), true, nil
}

func (s *Store) StoppedLands(_ context.Context, key land.Key) ([]land.Stopped, error) {
	defer s.lock()()
	var out []land.Stopped
	for _, l := range s.lands {
		if code := s.stopped(l); code != "" && l.Repo == key.Repo && l.Ref == key.Ref {
			out = append(out, land.Stopped{Land: clone(*l), Code: code})
		}
	}
	return out, nil
}

func (s *Store) LastEndedLand(_ context.Context, key land.Key, branch string) (land.Land, time.Time, bool, error) {
	defer s.lock()()
	for _, l := range slices.Backward(s.lands) {
		if l.Repo == key.Repo && l.Ref == key.Ref && l.Branch == branch && l.State.Ended() {
			return clone(*l), s.endedAt[l.ID], true, nil
		}
	}
	return land.Land{}, time.Time{}, false, nil
}

func (s *Store) ListLands(_ context.Context, f land.ListFilter, before int64, n int) ([]land.Listed, error) {
	defer s.lock()()
	var out []land.Listed
	kept := func(l *land.Land) bool { return l.Repo == f.Repo && (f.Refs == nil || slices.Contains(f.Refs, l.Ref)) }
	if f.After != "" {
		if !slices.ContainsFunc(s.lands, func(l *land.Land) bool { return l.ID == f.After && kept(l) }) {
			return nil, nil
		}
		if after := s.seq["land:"+f.After]; before <= 0 || after < before {
			before = after
		}
	}
	for _, l := range slices.Backward(s.lands) {
		seq := s.seq["land:"+l.ID]
		if len(out) == n {
			break
		}
		if kept(l) && (f.Ref == "" || l.Ref == f.Ref) && (f.State == "" || l.State == f.State) && (before <= 0 || seq < before) {
			out = append(out, land.Listed{Seq: seq, Land: s.whole(l)})
		}
	}
	return out, nil
}

func (s *Store) UnfinishedKeys(context.Context) ([]land.Key, error) {
	defer s.lock()()
	var out []land.Key
	seen := map[land.Key]bool{}
	for _, l := range s.lands {
		k := land.Key{Repo: l.Repo, Ref: l.Ref}
		if !l.State.Ended() && !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	return out, nil
}
