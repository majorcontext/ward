package memory

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"go.majorcontext.com/ward/internal/check"
	"go.majorcontext.com/ward/internal/land"
)

func (s *Store) keyHasPass(r check.Request) bool {
	for _, res := range s.results {
		if res.Key() == r.Key() && res.Status == check.StatusPass {
			return true
		}
	}
	return false
}

func (s *Store) keyHasFailAfter(r check.Request, id int64) bool {
	for _, res := range s.results {
		if res.Key() == r.Key() && res.Status != check.StatusPass && res.ID > id {
			return true
		}
	}
	return false
}

func (s *Store) close(r *check.Request, at time.Time) {
	r.Open = false
	s.closedAt[r.ID] = at
}

func (s *Store) findRequest(id string) *check.Request {
	for _, r := range s.requests {
		if r.ID == id {
			return r
		}
	}
	return nil
}

func (s *Store) insertRequest(r check.Request) {
	r = clone(r)
	r.Open = true
	s.requests = append(s.requests, &r)
	s.stamp("request:" + r.ID)
}

func (s *Store) Runs(_ context.Context, f check.RunFilter, before int64, n int, now time.Time) ([]check.Run, error) {
	defer s.lock()()
	var out []check.Run
	for _, r := range slices.Backward(s.requests) {
		if len(out) == n {
			break
		}
		seq := s.seq["request:"+r.ID]
		if r.Repo != f.Repo || !slices.Contains(f.Trees, r.Tree) && !slices.Contains(f.IDs, r.ID) || f.BaseTree != "" && r.BaseTree != f.BaseTree || before > 0 && seq >= before {
			continue
		}
		run := check.Run{Seq: seq, Request: clone(*r), ClosedAt: s.closedAt[r.ID]}
		for _, l := range s.leases {
			run.Leased = run.Leased || l.request == r.ID && l.until.After(now)
		}
		for _, res := range s.results {
			if res.RequestID == r.ID {
				run.Result = &res
			}
		}
		out = append(out, run)
	}
	return out, nil
}

var errDuplicateRequest = errors.New("memory: duplicate request id")

func (s *Store) OpenRequest(_ context.Context, r check.Request) (check.Request, bool, error) {
	defer s.lock()()
	for _, cur := range s.requests {
		if cur.Open && cur.Key() == r.Key() {
			return clone(*cur), false, nil
		}
	}
	if s.keyHasPass(r) || r.FailedAfter != nil && s.keyHasFailAfter(r, *r.FailedAfter) {
		return r, false, nil
	}
	if s.findRequest(r.ID) != nil {
		return check.Request{}, false, errDuplicateRequest
	}
	s.insertRequest(r)
	return r, true, nil
}

func (s *Store) Request(_ context.Context, id string) (check.Request, bool, error) {
	defer s.lock()()
	if r := s.findRequest(id); r != nil {
		return clone(*r), true, nil
	}
	return check.Request{}, false, nil
}

func (s *Store) OpenRequests(context.Context) ([]check.Request, error) {
	defer s.lock()()
	var out []check.Request
	for _, r := range s.requests {
		if r.Open {
			out = append(out, clone(*r))
		}
	}
	return out, nil
}

func (s *Store) Supersede(_ context.Context, old string, seen time.Time, next check.Request, now time.Time) (bool, error) {
	defer s.lock()()
	cur := s.findRequest(old)
	if cur == nil {
		return false, nil
	}
	if cur.Key() != next.Key() {
		return false, check.ErrKeyMismatch
	}
	if !cur.Open || !cur.AcceptedAt.Equal(seen) || s.keyHasPass(*cur) {
		return false, nil
	}
	var until time.Time
	for _, l := range s.leases {
		if l.request == old && l.until.After(now) && l.until.After(until) {
			until = l.until
		}
	}
	if !until.IsZero() {
		return false, &check.LeasedError{Until: until}
	}
	if s.findRequest(next.ID) != nil {
		return false, errDuplicateRequest
	}
	s.close(cur, now)
	s.insertRequest(next)
	return true, nil
}

func (s *Store) AddResult(_ context.Context, r check.Result) (bool, error) {
	defer s.lock()()
	if cur := s.findRequest(r.RequestID); cur != nil && cur.Key() != r.Key() {
		return false, check.ErrKeyMismatch
	}
	for _, have := range s.results {
		if have.RequestID == r.RequestID {
			return false, nil
		}
	}
	r.ID = int64(len(s.results) + 1)
	s.results = append(s.results, r)
	if cur := s.findRequest(r.RequestID); cur != nil {
		s.close(cur, s.now())
	}
	if r.Status == check.StatusPass {
		for _, cur := range s.requests {
			if cur.Key() == r.Key() && cur.Open {
				s.close(cur, s.now())
			}
		}
	}
	return true, nil
}

func (s *Store) Results(_ context.Context, repo, tree, hash, env, keyBase string) ([]check.Result, error) {
	defer s.lock()()
	var out []check.Result
	for _, r := range s.results {
		if r.Repo == repo && r.Tree == tree && r.Hash == hash && r.Env == env && r.KeyBase == keyBase {
			out = append(out, r)
		}
	}
	return out, nil
}

func (s *Store) MaxResultID(context.Context) (int64, error) {
	defer s.lock()()
	return int64(len(s.results)), nil
}

func (s *Store) liveLease(request string, now time.Time) bool {
	for _, l := range s.leases {
		if l.request == request && l.until.After(now) {
			return true
		}
	}
	return false
}

func (s *Store) leasable(r *check.Request, repos []string, now time.Time) bool {
	return r.Open && slices.Contains(repos, r.Repo) && !s.liveLease(r.ID, now)
}

func (s *Store) Waiting(ctx context.Context, repos []string, now time.Time) (int, error) {
	defer s.lock()()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, r := range s.requests {
		if s.leasable(r, repos, now) {
			n++
		}
	}
	return n, nil
}

func (s *Store) Lease(_ context.Context, repos []string, kid, leaseID string, now, until time.Time) (check.Request, bool, error) {
	defer s.lock()()
	for _, r := range s.requests {
		if !s.leasable(r, repos, now) {
			continue
		}
		s.leases = append(s.leases, lease{id: leaseID, request: r.ID, kid: kid, until: until})
		r.AcceptedAt = now
		return clone(*r), true, nil
	}
	return check.Request{}, false, nil
}

func (s *Store) RenewLease(_ context.Context, leaseID, kid string, repos []string, until time.Time) (bool, error) {
	defer s.lock()()
	for i, l := range s.leases {
		if l.id != leaseID || l.kid != kid {
			continue
		}
		r := s.findRequest(l.request)
		if r == nil || !r.Open || !slices.Contains(repos, r.Repo) {
			return false, nil
		}
		for _, n := range s.leases[i+1:] {
			if n.request == l.request {
				return false, nil
			}
		}
		s.leases[i].until = until
		return true, nil
	}
	return false, nil
}

func (s *Store) LeaseRepo(_ context.Context, leaseID, kid string, repos []string, now time.Time) (string, bool, error) {
	defer s.lock()()
	for i, l := range s.leases {
		if l.id != leaseID || l.kid != kid {
			continue
		}
		r := s.findRequest(l.request)
		if r == nil || !r.Open || !slices.Contains(repos, r.Repo) || !l.until.After(now) {
			return "", false, nil
		}
		for _, n := range s.leases[i+1:] {
			if n.request == l.request {
				return "", false, nil
			}
		}
		return r.Repo, true, nil
	}
	return "", false, nil
}

func (s *Store) Leased(_ context.Context, requestID, kid string) (bool, error) {
	defer s.lock()()
	for _, l := range s.leases {
		if l.request == requestID && l.kid == kid {
			return true, nil
		}
	}
	return false, nil
}

func micro(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMicro()
}

func (s *Store) Prune(_ context.Context, before time.Time) (int64, error) {
	defer s.lock()()
	var n int64
	newest := ""
	if len(s.requests) > 0 {
		newest = s.requests[len(s.requests)-1].ID
	}
	s.requests = slices.DeleteFunc(s.requests, func(r *check.Request) bool {
		gone := !r.Open && micro(s.closedAt[r.ID]) < micro(before) && r.ID != newest
		if gone {
			delete(s.closedAt, r.ID)
			delete(s.seq, "request:"+r.ID)
			n++
		}
		return gone
	})
	s.leases = slices.DeleteFunc(s.leases, func(l lease) bool {
		r := s.findRequest(l.request)
		gone := micro(l.until) < micro(before) && (r == nil || !r.Open)
		if gone {
			n++
		}
		return gone
	})
	s.lands = slices.DeleteFunc(s.lands, func(l *land.Land) bool {
		gone := l.State.Ended() && micro(s.endedAt[l.ID]) < micro(before)
		if gone {
			delete(s.endedAt, l.ID)
			delete(s.canceled, l.ID)
			delete(s.seq, "land:"+l.ID)
			n++
		}
		return gone
	})
	maps.DeleteFunc(s.passed, func(_ string, p passed) bool {
		gone := micro(p.at) < micro(before)
		if gone {
			n++
		}
		return gone
	})
	return n, nil
}
