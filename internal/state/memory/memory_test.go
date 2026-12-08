package memory_test

import (
	"testing"
	"time"

	"go.majorcontext.com/ward/internal/check"
	"go.majorcontext.com/ward/internal/check/checktest"
	"go.majorcontext.com/ward/internal/land"
	"go.majorcontext.com/ward/internal/land/landtest"
	"go.majorcontext.com/ward/internal/mirror"
	"go.majorcontext.com/ward/internal/mirror/mirrortest"
	"go.majorcontext.com/ward/internal/prune/prunetest"
	"go.majorcontext.com/ward/internal/state/memory"
)

func TestCheckStoreConformance(t *testing.T) {
	t.Parallel()
	checktest.Run(t, func(*testing.T) check.Store { return memory.New() })
}

func TestLandStoreConformance(t *testing.T) {
	t.Parallel()
	landtest.Run(t, func(*testing.T) land.Store { return memory.New() })
}

func TestMirrorStoreConformance(t *testing.T) {
	t.Parallel()
	mirrortest.Run(t, func(*testing.T) mirror.Store { return memory.New() })
}

func TestPruneStoreConformance(t *testing.T) {
	t.Parallel()
	prunetest.Run(t, func(_ *testing.T, now func() time.Time) prunetest.Store { return memory.New(memory.WithClock(now)) })
}
