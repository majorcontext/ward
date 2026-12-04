package prune_test

import (
	"context"
	"testing"
	"time"

	"github.com/majorcontext/ward/internal/prune"
	"github.com/majorcontext/ward/internal/workflow/manual"
)

type recorder struct{ cutoffs []time.Time }

func (r *recorder) Prune(_ context.Context, before time.Time) (int64, error) {
	r.cutoffs = append(r.cutoffs, before)
	return 0, nil
}

func TestPruneRunsAtStartThenEveryHour(t *testing.T) {
	t.Parallel()
	start, st := time.Unix(1_000_000, 0), &recorder{}
	var d *manual.Driver
	w := prune.New(prune.Config{Store: st, Now: func() time.Time { return d.Now() }})
	d = manual.New(manual.Config{Step: w.Step, Pending: w.Pending, Start: start})
	_ = d.Start(t.Context())
	d.Settle()
	d.Advance(prune.Every - time.Second)
	if len(st.cutoffs) != 1 || !st.cutoffs[0].Equal(start.Add(-prune.Keep)) {
		t.Fatalf("a start must prune what ended before the keep time, and nothing runs before the hour: %v", st.cutoffs)
	}
	d.Advance(time.Second)
	if len(st.cutoffs) != 2 {
		t.Fatalf("no prune at the hour: %v", st.cutoffs)
	}
}
