package prune_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"go.majorcontext.com/ward/internal/prune"
	"go.majorcontext.com/ward/internal/workflow/manual"
)

type recorder struct {
	cutoffs []time.Time
	err     error
}

func (r *recorder) Prune(_ context.Context, before time.Time) (int64, error) {
	r.cutoffs = append(r.cutoffs, before)
	return 0, r.err
}

func TestPruneRunsAtStartThenEveryHour(t *testing.T) {
	t.Parallel()
	start, st, outputs := time.Unix(1_000_000, 0), &recorder{}, &recorder{}
	var d *manual.Driver
	w := prune.New(prune.Config{Store: st, Outputs: outputs, Now: func() time.Time { return d.Now() }})
	d = manual.New(manual.Config{Step: w.Step, Pending: w.Pending, Start: start})
	_ = d.Start(t.Context())
	d.Settle()
	d.Advance(prune.Every - time.Second)
	if len(st.cutoffs) != 1 || !st.cutoffs[0].Equal(start.Add(-prune.Keep)) {
		t.Fatalf("a start must prune what ended before the keep time, and nothing runs before the hour: %v", st.cutoffs)
	}
	d.Advance(time.Second)
	if len(st.cutoffs) != 2 || !slices.EqualFunc(st.cutoffs, outputs.cutoffs, time.Time.Equal) {
		t.Fatalf("no prune at the hour: %v, outputs %v", st.cutoffs, outputs.cutoffs)
	}
	st.err = errors.New("locked")
	if _, err := w.Step(t.Context(), prune.Key); !errors.Is(err, st.err) || len(outputs.cutoffs) != 3 {
		t.Fatalf("a failed prune of the state: %v, outputs %v", err, outputs.cutoffs)
	}
}
