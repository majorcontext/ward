package land

import (
	"context"
	"time"

	"github.com/majorcontext/motte/api"

	"github.com/majorcontext/ward/internal/check"
	"github.com/majorcontext/ward/wardapi"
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
	CodeTimeout     = wardapi.CodeLandTimeout
	CodeCheckFailed = wardapi.CodeCheckFailed
	CodeStale       = wardapi.CodeLandStale
	CodeInternal    = wardapi.CodeInternal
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
	// ID is the land id that motte sees when the call lands a batch. It is empty for a call of one land.
	ID string `json:"id,omitempty"`
	// Tip, FastForward and Commits are the part of a batch that belongs to this land.
	Tip         string             `json:"tip,omitempty"`
	FastForward bool               `json:"fast_forward,omitempty"`
	Commits     []api.LandedCommit `json:"commits,omitempty"`
}

// Land is the record of one land. Attempt counts the times that the land reached step 5, and Call is the call of the latest. Mark is the result position after which a fail counts for this land.
type Land struct {
	ID            string             `json:"id"`
	Repo          string             `json:"repo"`
	Ref           string             `json:"ref"`
	Branch        string             `json:"branch"`
	Base          string             `json:"base"`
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
}

type Trial struct {
	Head       string        `json:"head"`
	Base       string        `json:"base"`
	Generation int64         `json:"generation"`
	Tree       string        `json:"tree"`
	Tip        string        `json:"tip"`
	From       string        `json:"from"`
	FromTree   string        `json:"from_tree"`
	Checks     []check.Check `json:"checks"`
}

// Key names the queue of a land.
type Key struct{ Repo, Ref string }

// Store is the transactional state of the lands. Each method that writes is one transaction.
type Store interface {
	// InsertLand stores a new land. Lands of one key keep the order of insertion.
	InsertLand(ctx context.Context, l Land) error
	Land(ctx context.Context, id string) (Land, bool, error)
	// NextLands returns up to n of the oldest lands of the key that have not ended, oldest first.
	NextLands(ctx context.Context, key Key, n int) ([]Land, error)
	// SaveLands writes the lands in one transaction: all of them change, or none.
	SaveLands(ctx context.Context, ls ...Land) error
	// UnfinishedKeys returns the key of every land that has not ended.
	UnfinishedKeys(ctx context.Context) ([]Key, error)
}
