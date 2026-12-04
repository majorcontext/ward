// Package syncer is the seam between the mirror and the work that needs git and a disk. The mirror owns it. gitsyncer runs the
// git binary over a cache of clones, and fakesyncer keeps a commit graph in memory.
package syncer

import (
	"context"

	"github.com/majorcontext/ward/internal/gitremote"
)

type Endpoint struct {
	URL  string
	Cred gitremote.Cred
}

// Source is where the commits come from. Cred is called only when a fetch is needed, so a push of deletes mints no credential.
type Source struct {
	URL  string
	Cred func(ctx context.Context) (gitremote.Cred, error)
}

// PushRequest asks for the push of the specs from the clone of Repo to Remote. The clone gets the commits of the specs from Source
// when it lacks them.
type PushRequest struct {
	Repo   string
	Source Source
	Remote Endpoint
	Specs  []gitremote.PushSpec
}

// Result is the result of one spec of a Push. Err is set when the spec was not pushed: a *SourceError for a commit that could not be
// fetched, or the failure of the call that the spec shared with the others. Every spec of a call has a Result.
type Result struct {
	Outcome gitremote.Outcome
	Err     error
}

// PushSourceRequest asks for the push of the specs from the clone of Repo to Target. A commit that the clone lacks comes from
// Origin, by the ref of its spec. A delete needs no Origin.
type PushSourceRequest struct {
	Repo   string
	Target Endpoint
	Origin Endpoint
	Specs  []gitremote.PushSpec
}

type SeedLimits struct {
	Objects  int
	Packed   int64
	Inflated int64
}

// SeedPlanRequest asks for the pushes that copy the refs of Remote that Patterns match into a store whose refs are TargetRefs
// (stored name to commit).
type SeedPlanRequest struct {
	Repo       string
	Remote     Endpoint
	Patterns   []string
	TargetRefs map[string]string
	Limits     SeedLimits
}

type SeedPush struct {
	Stored string
	Git    string
	Lease  string
	Commit string
}

type CacheState struct {
	Bytes      int64
	OverBudget bool
}

// SourceError is a failure to get commits from the source. Transport is true when the network or the source failed, and false
// when the clone did.
type SourceError struct {
	Err       error
	Transport bool
}

func (e *SourceError) Error() string { return "source: " + e.Err.Error() }
func (e *SourceError) Unwrap() error { return e.Err }

type LocalError struct{ Err error }

func (e *LocalError) Error() string { return "local: " + e.Err.Error() }
func (e *LocalError) Unwrap() error { return e.Err }

// Syncer does the work that needs git and a disk. Each call needs nothing from an earlier call, and no call names a path: the
// clone of a repository is private to the implementation.
type Syncer interface {
	Push(ctx context.Context, req PushRequest) (map[string]Result, error)
	PushSource(ctx context.Context, req PushSourceRequest) (map[string]gitremote.Outcome, error)
	SeedPlan(ctx context.Context, req SeedPlanRequest) ([]SeedPush, error)
	Trim(ctx context.Context) (CacheState, error)
}

// PlanChunks splits n commits into pushes. It returns the index of the last commit of each push, in order. fits(from, to)
// says whether the objects of commit to that commit from does not reach (from -1 means none) fit in one push. A commit
// that does not fit alone is still a push of its own.
func PlanChunks(n int, fits func(from, to int) bool) []int {
	var out []int
	for from := -1; from < n-1; {
		lo, hi := from+1, n-1
		if fits(from, hi) {
			lo = hi
		}
		for lo < hi {
			mid := lo + (hi-lo+1)/2
			if fits(from, mid) {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		out = append(out, lo)
		from = lo
	}
	return out
}
