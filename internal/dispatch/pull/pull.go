// Package pull is the queue that runners poll. A runner dials out to ward, holds a lease on a
// request while it runs it, and renews the lease. A lease that is not renewed ends, and the same request is leasable again.
package pull

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"slices"
	"time"

	"github.com/majorcontext/ward/internal/check"
	"github.com/majorcontext/ward/runnerproto"
)

const (
	// LeaseTTL is how long a lease lasts without a renewal.
	LeaseTTL = 60 * time.Second
)

var (
	// ErrUnknownRunner means that the kid is registered for no pull repository.
	ErrUnknownRunner = errors.New("pull: runner not registered")
	// ErrWeakIsolation means that the sandbox of the runner is weaker than every repository that it serves allows.
	ErrWeakIsolation = errors.New("pull: sandbox weaker than the minimum")
	// ErrLeaseLost means that the lease ended, was replaced, or its request is closed.
	ErrLeaseLost = errors.New("pull: lease lost")
)

// Queue is the queue of the pull repositories.
type Queue struct {
	store   check.Store
	clock   check.Clock
	runners map[string]check.Runner
}

// New returns a queue for the pull runners in runners. A nil clock means the wall clock.
func New(store check.Store, runners []check.Runner, clock check.Clock) *Queue {
	if clock == nil {
		clock = check.RealClock()
	}
	q := &Queue{store: store, clock: clock, runners: map[string]check.Runner{}}
	for _, r := range runners {
		q.runners[r.Repo] = r
	}
	return q
}

// repos returns the repositories that kid may serve with a sandbox of level iso.
func (q *Queue) repos(kid string, iso runnerproto.Isolation) ([]string, error) {
	var out []string
	known := false
	for repo, r := range q.runners {
		for _, k := range r.Kids {
			if k != kid {
				continue
			}
			known = true
			if iso.AtLeast(runnerproto.Isolation(r.MinIsolation)) {
				out = append(out, repo)
			}
		}
	}
	switch {
	case !known:
		return nil, ErrUnknownRunner
	case len(out) == 0:
		return nil, ErrWeakIsolation
	}
	return out, nil
}

// Lease waits up to wait for a request of a repository that kid serves, and leases it. It reads the store again every check.PollEvery on the injected clock, so the answer does not depend on which process opened the request. It returns false when none came.
func (q *Queue) Lease(ctx context.Context, kid string, iso runnerproto.Isolation, wait time.Duration) (runnerproto.Lease, bool, error) {
	repos, err := q.repos(kid, iso)
	if err != nil {
		return runnerproto.Lease{}, false, err
	}
	end := q.clock.Now().Add(wait)
	for {
		if err := ctx.Err(); err != nil {
			return runnerproto.Lease{}, false, err
		}
		id, err := newID()
		if err != nil {
			return runnerproto.Lease{}, false, err
		}
		now := q.clock.Now()
		req, ok, err := q.store.Lease(ctx, repos, kid, id, now, now.Add(LeaseTTL))
		if err != nil {
			return runnerproto.Lease{}, false, err
		}
		if ok && req.Check.Egress && !slices.Contains(q.runners[req.Repo].EgressChecks, req.Check.Name) {
			if _, err := q.store.AddResult(ctx, check.Result{RequestID: req.ID, Repo: req.Repo, Tree: req.Key().Tree, Hash: req.Hash, Env: req.Env, KeyBase: req.KeyBase, Status: check.StatusFail,
				Summary: "the check needs egress, which the runner entry of the repository does not allow"}); err != nil {
				return runnerproto.Lease{}, false, err
			}
			continue
		}
		if ok {
			return runnerproto.Lease{LeaseID: id, TTLSeconds: int(LeaseTTL / time.Second), Request: runnerproto.Request{
				RequestID: req.ID, Repo: req.Repo, Tree: req.Tree, Commit: req.Commit, Check: req.Check, CheckHash: req.Hash, Env: req.Env, Base: req.Base, BaseTree: req.BaseTree}}, true, nil
		}
		remaining := end.Sub(q.clock.Now())
		if remaining <= 0 {
			return runnerproto.Lease{}, false, nil
		}
		select {
		case <-q.clock.After(min(check.PollEvery, remaining)):
		case <-ctx.Done():
			return runnerproto.Lease{}, false, ctx.Err()
		}
	}
}

// Renew extends the lease leaseID of kid by LeaseTTL from now. It refuses a kid that no pull repository registers any more.
func (q *Queue) Renew(ctx context.Context, kid, leaseID string) (runnerproto.Renewal, error) {
	repos, err := q.served(kid)
	if err != nil {
		return runnerproto.Renewal{}, err
	}
	ok, err := q.store.RenewLease(ctx, leaseID, kid, repos, q.clock.Now().Add(LeaseTTL))
	switch {
	case err != nil:
		return runnerproto.Renewal{}, err
	case !ok:
		return runnerproto.Renewal{}, ErrLeaseLost
	}
	return runnerproto.Renewal{TTLSeconds: int(LeaseTTL / time.Second)}, nil
}

// LeaseRepo returns the repository of the live lease leaseID of kid. It refuses a kid that no pull repository registers any
// more, and a lease that ended.
func (q *Queue) LeaseRepo(ctx context.Context, kid, leaseID string) (string, error) {
	repos, err := q.served(kid)
	if err != nil {
		return "", err
	}
	repo, ok, err := q.store.LeaseRepo(ctx, leaseID, kid, repos, q.clock.Now())
	switch {
	case err != nil:
		return "", err
	case !ok:
		return "", ErrLeaseLost
	}
	return repo, nil
}

func (q *Queue) served(kid string) ([]string, error) {
	var repos []string
	for repo, r := range q.runners {
		if slices.Contains(r.Kids, kid) {
			repos = append(repos, repo)
		}
	}
	if len(repos) == 0 {
		return nil, ErrUnknownRunner
	}
	return repos, nil
}

func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
