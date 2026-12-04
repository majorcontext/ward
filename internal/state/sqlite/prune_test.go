package sqlite_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/majorcontext/ward/internal/prune/prunetest"
	"github.com/majorcontext/ward/internal/state/sqlite"
)

func TestPruneStoreConformance(t *testing.T) {
	t.Parallel()
	prunetest.Run(t, func(t *testing.T, now func() time.Time) prunetest.Store {
		s, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "state.db"), sqlite.WithClock(now))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	})
}
