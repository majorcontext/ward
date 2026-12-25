package sqlite_test

import (
	"testing"
	"time"

	"go.majorcontext.com/ward/internal/audit/audittest"
	"go.majorcontext.com/ward/internal/home/hometest"
	"go.majorcontext.com/ward/internal/prune/prunetest"
	"go.majorcontext.com/ward/internal/state/sqlite"
)

func TestPruneStoreConformance(t *testing.T) {
	t.Parallel()
	prunetest.Run(t, func(t *testing.T, now func() time.Time) prunetest.Store { return open(t, sqlite.WithClock(now)) })
}

func TestHomeStoreConformance(t *testing.T) {
	t.Parallel()
	hometest.Run(t, func(t *testing.T, now func() time.Time) hometest.Store { return open(t, sqlite.WithClock(now)) })
}

func TestAuditStoreConformance(t *testing.T) {
	t.Parallel()
	audittest.Run(t, func(t *testing.T, now func() time.Time) audittest.Store { return open(t, sqlite.WithClock(now)) })
}
