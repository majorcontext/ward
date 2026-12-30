package land

import (
	"context"
	"errors"
	"slices"
	"time"

	"go.majorcontext.com/motte/api"
	"go.majorcontext.com/motte/meta"

	"go.majorcontext.com/ward/internal/check"
	"go.majorcontext.com/ward/wardapi"
)

// State is the state of a land.
type State = wardapi.LandState

const (
	Queued   = wardapi.LandQueued
	Checking = wardapi.LandChecking
	Landing  = wardapi.LandLanding
	Landed   = wardapi.LandLanded
	Failed   = wardapi.LandFailed
)

// The codes of a failed land.
const (
	CodeConflict    = wardapi.CodeLandConflict
	CodeInvalid     = wardapi.CodeLandInvalid
	CodeRequired    = wardapi.CodeRequiredMissing
	CodeReserved    = wardapi.CodeReservedPath
	CodeTimeout     = wardapi.CodeLandTimeout
	CodeCheckFailed = wardapi.CodeCheckFailed
	CodeStale       = wardapi.CodeLandStale
	CodeHome        = wardapi.CodeHomeElsewhere
	CodeInternal    = wardapi.CodeInternal
	CodeCanceled    = wardapi.CodeLandCanceled
	CodeKeyRevoked  = wardapi.CodeKeyRevoked
)

// CheckState is one required check and its state.
type CheckState = wardapi.LandCheck

// Error says why a land failed.
type Error = wardapi.Error

// Call is the final land call to motte, stored before it is sent so that a repeat after a restart carries the same values.
type Call struct {
	Base      string `json:"base"`
	Head      string `json:"head"`
	Tree      string `json:"tree"`
	BranchGen int64  `json:"branch_generation"`
	// NotBefore is the time before which the call is not sent again after it had no definite answer.
	NotBefore time.Time `json:"not_before,omitzero"`
}

// Land is the record of one land. Attempt counts the times that the land reached step 5, and Call is the call of the latest. Mark is the result position after which a fail counts for this land.
type Land struct {
	ID            string             `json:"id"`
	Repo          string             `json:"repo"`
	Ref           string             `json:"ref"`
	Branch        string             `json:"branch"`
	Base          string             `json:"base"`
	Head          string             `json:"head,omitempty"`
	DeleteBranch  bool               `json:"delete_branch"`
	State         State              `json:"state"`
	Tree          string             `json:"tree"`
	Checks        []CheckState       `json:"checks"`
	Tip           string             `json:"tip"`
	Generation    int64              `json:"generation"`
	FastForward   bool               `json:"fast_forward"`
	Commits       []api.LandedCommit `json:"commits"`
	BranchDeleted bool               `json:"branch_deleted"`
	Error         *Error             `json:"error,omitempty"`
	Retries       int                `json:"retries"`
	Mark          int64              `json:"mark"`
	Attempt       int                `json:"attempt"`
	Call          *Call              `json:"call,omitempty"`
	Trial         *Trial             `json:"trial,omitempty"`
	// Actor made the request. It is zero for a land that an earlier release stored.
	Actor    meta.Actor `json:"actor,omitzero"`
	Owner    string     `json:"owner,omitempty"`
	Reserved bool       `json:"reserved,omitempty"`
	// CreatedAt is zero for a land that an earlier release stored.
	CreatedAt time.Time `json:"created_at,omitzero"`
	// EndedAt is the time of the save that ended the land. The store sets it in Land and ListLands, and a save ignores it.
	EndedAt time.Time `json:"-"`
}

// Public names what the scope lands:read may see of a repository.
type Public struct {
	Repo   string   `json:"repo"`
	Refs   []string `json:"refs"`
	Checks []string `json:"checks"`
	// Outputs are the checks of Checks whose output everybody may read. UnlandedOutputs adds the lands that
	// did not land and the passes that a land reused, so it is only for a repository whose changes are all public.
	Outputs         []string `json:"outputs"`
	UnlandedOutputs bool     `json:"unlanded_outputs"`
}

// StartedBy reports whether the key kid of another server made the land.
func (l Land) StartedBy(kid string) bool {
	return l.Actor.Class == meta.KeyServer && l.Actor.Device == kid
}

// AuditEntry returns the audit row of a land that ended at the time at: its result is landed, or the code of the failure.
func (l Land) AuditEntry(at time.Time) meta.AuditEntry {
	e := meta.LandAudit(l.Repo, l.Ref, l.Actor)
	e.At, e.Result = at, string(l.State)
	if l.Error != nil {
		e.Result = string(l.Error.Code)
	}
	return e
}

type Trial struct {
	Head       string           `json:"head"`
	Base       string           `json:"base"`
	Generation int64            `json:"generation"`
	Tree       string           `json:"tree"`
	Tip        string           `json:"tip"`
	From       string           `json:"from"`
	FromTree   string           `json:"from_tree"`
	Checks     []check.Required `json:"checks"`
	Views      []View           `json:"views,omitempty"`
}

type View struct {
	Tree     string `json:"tree"`
	Commit   string `json:"commit"`
	BaseTree string `json:"base_tree"`
	Base     string `json:"base"`
}

func (l Land) Trees() []string {
	out := []string{l.Tree}
	if l.Trial != nil {
		for _, v := range l.Trial.Views {
			if !slices.Contains(out, v.Tree) {
				out = append(out, v.Tree)
			}
		}
	}
	return out
}

// Judged reports whether the checks of the land judge tree as a change of baseTree.
func (l Land) Judged(tree, baseTree string) bool {
	return l.Trial != nil && (tree == l.Tree && baseTree == l.Trial.FromTree ||
		slices.ContainsFunc(l.Trial.Views, func(v View) bool { return v.Tree == tree && v.BaseTree == baseTree }))
}

// PassedBy reports whether a check of the land passed with the result of the request.
func (l Land) PassedBy(requestID string) bool {
	return slices.ContainsFunc(l.Checks, func(c CheckState) bool {
		return c.RequestID == requestID && (c.State == check.Pass || c.State == check.Flaky)
	})
}

// Key names the queue of a land.
type Key struct{ Repo, Ref string }

var ErrBatchKeys = errors.New("land: a batch of lands names more than one queue key")

var ErrKeyChanged = errors.New("land: a save changes the queue key of a land")

// ErrStopped means that a land that would begin its final call is stopped.
var ErrStopped = errors.New("land: the land is stopped")

// Stopped is a land that must end before its final call begins, and the code of its end.
type Stopped struct {
	Land Land
	Code wardapi.Code
}

const CancelAuditRoute = "land-cancel"

func CancelAudit(l Land, at time.Time, by meta.Actor) meta.AuditEntry {
	e := meta.LandAudit(l.Repo, l.Ref, by)
	e.At, e.Route, e.Result = at, CancelAuditRoute, "canceled"
	return e
}

func CheckBatch(ls []Land) error {
	for _, l := range ls {
		if l.Repo != ls[0].Repo || l.Ref != ls[0].Ref {
			return ErrBatchKeys
		}
	}
	return nil
}

// Store is the transactional state of the lands. Each method that writes is one transaction.
type Store interface {
	// InsertLand stores a new land, or returns ErrIDInUse when a land that went to another server has its ID. Lands of one
	// key keep the order of insertion. It returns ErrTooManyOpen and stores nothing when l has an owner, and maxOpen lands of
	// that owner in the repository of l, or OwnerOpenFactor times maxOpen lands of that owner in all, have not ended.
	InsertLand(ctx context.Context, l Land, maxOpen int) error
	Land(ctx context.Context, id string) (Land, bool, error)
	// NextLands returns up to n of the oldest lands of the key that have not ended, oldest first.
	NextLands(ctx context.Context, key Key, n int) ([]Land, error)
	// SaveLands writes the lands of one queue key in one transaction: all of them change, or none. It changes none and returns
	// ErrBatchKeys when the lands name more than one key, and ErrKeyChanged when a land names another key than the stored land.
	// It changes none and returns ErrStopped when a stopped land would change to the state landing. After CancelLand, or
	// RevokeKey of the key registry in the same state, returned, no save makes that change: the store serializes them.
	// The first save that ends a land stores its AuditEntry in the same transaction. A later save of it stores none.
	SaveLands(ctx context.Context, ls ...Land) error
	// CancelLand stops a land that has not ended, for good, and returns the land as it is. The first cancel of a land stores
	// its CancelAudit in the same transaction. SaveLands never undoes a cancel.
	CancelLand(ctx context.Context, id string, by meta.Actor) (Land, bool, error)
	// StoppedLands returns the queued and checking lands of the key that are canceled, or whose actor names a revoked key as
	// its device or its agent, oldest first.
	StoppedLands(ctx context.Context, key Key) ([]Stopped, error)
	// LandsBefore returns the number of older lands of the key of the land that have not ended. It returns 0 for an unknown land.
	LandsBefore(ctx context.Context, id string) (int, error)
	// UnfinishedKeys returns the key of every land that has not ended.
	UnfinishedKeys(ctx context.Context) ([]Key, error)
	LastEndedLand(ctx context.Context, key Key, branch string) (Land, time.Time, bool, error)
	ListLands(ctx context.Context, f ListFilter, before int64, n int) ([]Listed, error)
}

type ListFilter struct {
	Repo, Ref string
	State     State
	// Refs, when it is not nil, keeps the lands onto these refs.
	Refs []string
	// After, when it is set, is the ID of a land of Repo and Refs. Only older lands follow, and none when there is no such
	// land.
	After string
}

type Listed struct {
	Seq  int64
	Land Land
}
