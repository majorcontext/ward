package prune_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/majorcontext/ward/internal/prune"
	"github.com/majorcontext/ward/internal/workflow/manual"
)

type fakeStore struct {
	cutoffs []time.Time
	fail    bool
}

func (f *fakeStore) Prune(_ context.Context, before time.Time) (int64, error) {
	f.cutoffs = append(f.cutoffs, before)
	if f.fail {
		return 0, errors.New("store down")
	}
	return 1, nil
}

func TestPruneRunsAtStartThenEveryHourAndRetriesAFailure(t *testing.T) {
	t.Parallel()
	start := time.Unix(1_000_000, 0)
	st := &fakeStore{}
	var d *manual.Driver
	w := prune.New(prune.Config{Store: st, Now: func() time.Time { return d.Now() }})
	d = manual.New(manual.Config{Step: w.Step, Pending: w.Pending, Start: start})
	if err := d.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	d.Settle()
	if len(st.cutoffs) != 1 || !st.cutoffs[0].Equal(start.Add(-prune.Keep)) {
		t.Fatalf("a start must prune what ended before the keep time: %v", st.cutoffs)
	}
	d.Advance(prune.Every - time.Second)
	if len(st.cutoffs) != 1 {
		t.Fatalf("a prune ran before the hour: %v", st.cutoffs)
	}
	st.fail = true
	d.Advance(time.Second)
	if len(st.cutoffs) != 2 {
		t.Fatalf("no prune at the hour: %v", st.cutoffs)
	}
	st.fail = false
	d.Advance(time.Second)
	if len(st.cutoffs) != 3 {
		t.Fatalf("a failed prune must run again after the backoff, not after the hour: %v", st.cutoffs)
	}
}
