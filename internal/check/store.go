package check

import (
	"cmp"
	"context"
	"errors"
	"time"

	"go.majorcontext.com/ward/runnerproto"
)

// Status is the outcome that a runner reports.
type Status = runnerproto.Status

const (
	StatusPass = runnerproto.Pass
	StatusFail = runnerproto.Fail
)

// Request is one check request to a runner. It is open until a result or a newer request for its key ends it.
type Request struct {
	ID       string
	Repo     string
	Tree     string
	Commit   string
	Check    Check
	Hash     string
	Env      string
	Base     string
	BaseTree string
	KeyTree  string
	// KeyBase is the base tree of the result key of a change-keyed check, and empty for the default key.
	KeyBase    string
	AcceptedAt time.Time
	Open       bool
	// FailedAfter, when set, makes OpenRequest open no request while the key has a fail with a result ID above it.
	FailedAfter *int64
}

// Result is a fact about the content of a tree. Its ID orders results across the store.
type Result struct {
	ID        int64
	RequestID string
	Repo      string
	Tree      string
	Hash      string
	Env       string
	KeyBase   string
	Status    Status
	Summary   string
	LogURL    string
}

type RunFilter struct {
	Repo     string
	Trees    []string
	BaseTree string
	// IDs adds the runs of these requests to the runs of Trees.
	IDs []string
}

type Run struct {
	Seq      int64
	Request  Request
	ClosedAt time.Time
	Leased   bool
	Result   *Result
}

type Key struct{ Repo, Tree, Hash, Env, KeyBase string }

func (r Request) Key() Key { return Key{r.Repo, cmp.Or(r.KeyTree, r.Tree), r.Hash, r.Env, r.KeyBase} }

func (r Result) Key() Key { return Key{r.Repo, r.Tree, r.Hash, r.Env, r.KeyBase} }

var ErrKeyMismatch = errors.New("check: the key differs from the key of the request")

// LeasedError means that a runner holds a live lease on the request, so the request is not replaced. Until is the end of
// the lease.
type LeasedError struct{ Until time.Time }

func (e *LeasedError) Error() string { return "check: the request has a live lease" }

// Store is the transactional state of requests and results. Each method that writes is one transaction.
type Store interface {
	// OpenRequest returns the open request for the key of r. With no open request and no pass for the key, it stores r and returns it with true.
	OpenRequest(ctx context.Context, r Request) (Request, bool, error)
	Request(ctx context.Context, id string) (Request, bool, error)
	OpenRequests(ctx context.Context) ([]Request, error)
	// Supersede closes the request old and stores next, an open request for the same key. It changes nothing and returns
	// ErrKeyMismatch when old exists and next has another key. It does nothing and returns false
	// when old is no longer open, the key has a pass, or old has an AcceptedAt other than seen. It does nothing and returns
	// a *LeasedError when a runner holds a lease on old that is live at now.
	Supersede(ctx context.Context, old string, seen time.Time, next Request, now time.Time) (bool, error)
	// AddResult stores a result and closes its request. It stores nothing and returns ErrKeyMismatch when the request exists
	// and the result has another key. A pass also closes every other open request for the key.
	// It returns false and changes nothing when the request already has a result.
	AddResult(ctx context.Context, r Result) (bool, error)
	// Results returns the results of one key, oldest first.
	Results(ctx context.Context, repo, tree, hash, env, keyBase string) ([]Result, error)
	Runs(ctx context.Context, f RunFilter, before int64, n int, now time.Time) ([]Run, error)
	MaxResultID(ctx context.Context) (int64, error)
	// Lease gives kid, under leaseID, the oldest open request of one of repos that has no live lease, until the time until.
	// A lease that passed its time is dead, so its request is leasable again with the same ID. The returned request has
	// AcceptedAt set to now.
	Lease(ctx context.Context, repos []string, kid, leaseID string, now, until time.Time) (Request, bool, error)
	// Waiting returns the number of requests that Lease could give at now for repos.
	Waiting(ctx context.Context, repos []string, now time.Time) (int, error)
	// RenewLease moves the end of a lease that kid holds. It returns false when the request is closed, when its repository
	// is not in repos, when a newer lease replaced the lease, or when kid does not hold it.
	RenewLease(ctx context.Context, leaseID, kid string, repos []string, until time.Time) (bool, error)
	// LeaseRepo returns the repository of the request of a lease that kid holds and that is live at now. It returns false when
	// the lease passed its time, when the request is closed, when its repository is not in repos, when a newer lease replaced
	// the lease, or when kid does not hold it.
	LeaseRepo(ctx context.Context, leaseID, kid string, repos []string, now time.Time) (string, bool, error)
	// Leased reports whether kid has held a lease on the request.
	Leased(ctx context.Context, requestID, kid string) (bool, error)
}
