package mirror

import (
	"context"
	"time"

	"go.majorcontext.com/motte/api"
)

// Class is the class of a failed action.
type Class string

const (
	ClassMotte             Class = "motte"
	ClassRemoteUnreachable Class = "remote_unreachable"
	ClassRemoteAuth        Class = "remote_auth"
	ClassRemoteRejected    Class = "remote_rejected"
	ClassLocal             Class = "local"
)

// Ref is the state of one ref of one mirror. PushedSet is false while ward knows nothing about the remote value.
type Ref struct {
	Mirror        string
	Name          string
	LastPartition int
	LastSeq       int64
	Dirty         bool
	Version       int64
	DirtySince    time.Time
	Pushed        string
	PushedSet     bool
	Attempts      int
	NextAttempt   time.Time
	Failure       Class
	Message       string
	FailureSince  time.Time
	PushedAt      time.Time
}

// SeedRef is the motte value that a seed expects for a ref. Commit is the last value that ward wrote or found (empty for
// absence). Next is the value of a push that may or may not have landed (empty when none is under way).
type SeedRef struct{ Commit, Next string }

// Service is the state that belongs to the process and not to a mirror.
type Service struct {
	SubscriptionID string
	EventsCursor   string
	LastSeq        map[int]int64
	ResetEpoch     int64
	// Events is the source that the stored cursors belong to.
	Events EventSource
}

// HookResult is how the sequence of a delivered event compares with the partition state.
type HookResult int

const (
	HookBaseline HookResult = iota
	HookInOrder
	HookRepeat
	HookGap
)

func ClassifyHook(known bool, last, seq int64) HookResult {
	switch {
	case !known:
		return HookBaseline
	case seq <= last:
		return HookRepeat
	case seq > last+1:
		return HookGap
	}
	return HookInOrder
}

// Stats summarises the refs of one mirror.
type Stats struct {
	Mirror      string
	Reconciled  bool
	Dirty       int
	Failing     map[Class]int
	OldestDirty time.Time
}

const (
	ServiceScope    = ""
	WantInit        = "init"
	WantCatchUp     = "catchup"
	WantReset       = "reset"
	WantBoot        = "boot"
	WantCleanup     = "cleanup"
	WantReconcile   = "reconcile"
	WantSeed        = "seed"
	WantSeedRefused = "seed_refused"
)

type Want struct {
	Scope, Kind string
	Version     int64
	Attempts    int
	NextAt      time.Time
	Message     string
	Tag         int64
	// Since is the time of the oldest request that no run has finished.
	Since time.Time
}

// Store is the transactional state store. Each method that writes is one transaction.
type Store interface {
	Ping(ctx context.Context) error
	Service(ctx context.Context) (Service, error)
	// SetSubscription stores the subscription and the events cursor. With clearSeq it also clears last_seq of every partition.
	SetSubscription(ctx context.Context, id, cursor string, clearSeq bool) error
	Classify(ctx context.Context, ev api.Event) (HookResult, error)
	Triggers(ctx context.Context, mirror string, events []api.Event, now time.Time) error
	RecordHook(ctx context.Context, ev api.Event) (HookResult, error)
	RecordPage(ctx context.Context, events []api.Event, cursor string) error
	// Due returns the dirty refs of a mirror that may be acted on now, and the earliest later next_attempt (zero if none).
	Due(ctx context.Context, mirror string, now time.Time) ([]Ref, time.Time, error)
	// RecordPush stores a push result. It clears dirty only when the version of the ref is still version.
	RecordPush(ctx context.Context, mirror, ref string, version int64, pushed string, now time.Time) error
	// RecordFailure counts a failed action. It moves next_attempt only when the version of the ref is still version.
	RecordFailure(ctx context.Context, mirror, ref string, version int64, class Class, message string, next, now time.Time) error
	SetPushed(ctx context.Context, mirror, ref, pushed string) error
	// Reconciled triggers each ref of targets, sets its pushed value, and records the mirror. A ref is dirty at least since the
	// oldest request of the reconcile, because its change can be that old.
	Reconciled(ctx context.Context, mirror string, targets map[string]string, now time.Time, version, epoch int64) error
	Wants(ctx context.Context) ([]Want, error)
	// RequestWant gives the want a new version. It keeps Since of a want that exists.
	RequestWant(ctx context.Context, scope, kind, message string, tag int64, now time.Time) error
	DeferWant(ctx context.Context, scope, kind string, version int64, attempts int, next time.Time) error
	ClearWant(ctx context.Context, scope, kind string, version int64) error
	// FinishReset stores the subscription, makes it the event source and requests a reconcile of the mirrors.
	FinishReset(ctx context.Context, id, cursor string, version int64, mirrors []string, now time.Time) error
	// StartPolling makes polling the event source and requests a reconcile of the mirrors. It removes every read cursor and the
	// wants of the subscription.
	StartPolling(ctx context.Context, mirrors []string, now time.Time) error
	// ResetReads removes every read cursor and clears the reset want at the version.
	ResetReads(ctx context.Context, version int64) error
	// ReadCursor returns the read cursor of a repository, or empty when it has none.
	ReadCursor(ctx context.Context, repo string) (string, error)
	// StartRead stores a cursor that skips events, and requests a reconcile of the mirrors in the same transaction.
	StartRead(ctx context.Context, repo, cursor string, mirrors []string, now time.Time) error
	// RecordRead moves the read cursor of a repository from one value to the next. It returns false when the stored cursor is
	// not from, because a reset ran during the read.
	RecordRead(ctx context.Context, repo, from, to string) (bool, error)
	MirrorEpoch(ctx context.Context, mirror string) (int64, error)
	FinishSeed(ctx context.Context, mirror string, now time.Time) error
	// Seed returns the seed record of a mirror: empty, started or done.
	Seed(ctx context.Context, mirror string) (string, error)
	SetSeed(ctx context.Context, mirror, state string) error
	// SeedRefs returns what a seed expects motte to hold for each ref it has written or may write.
	SeedRefs(ctx context.Context, mirror string) (map[string]SeedRef, error)
	SetSeedRef(ctx context.Context, mirror, ref string, r SeedRef) error
	// SeedCleaned reports whether the cleanup of the seed record has run.
	SeedCleaned(ctx context.Context, mirror string) (bool, error)
	// FinishSeedCleanup removes refs from the seed record and from the ref state of the mirror, and records the cleanup.
	FinishSeedCleanup(ctx context.Context, mirror string, refs []string) error
	HasMirror(ctx context.Context, name string) (bool, error)
	// ExpireMirrors sets the epoch of each recorded mirror that names does not hold to -1. It keeps the record, because a mirror
	// without one could seed again.
	ExpireMirrors(ctx context.Context, names []string) error
	StateRefs(ctx context.Context, mirror string) ([]string, error)
	Refs(ctx context.Context, mirror, after string, limit int) ([]Ref, error)
	Stats(ctx context.Context) ([]Stats, error)
	// OldestChange returns the time of the oldest dirty ref or open request for a reconcile of the mirrors, zero if none. It reads
	// both from one snapshot, because the end of a reconcile turns its request into dirty refs.
	OldestChange(ctx context.Context, mirrors []string) (time.Time, error)
}
