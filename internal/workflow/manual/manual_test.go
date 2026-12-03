package manual_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/majorcontext/ward/internal/workflow"
	"github.com/majorcontext/ward/internal/workflow/manual"
	"github.com/majorcontext/ward/internal/workflow/workflowtest"
)

func TestConformance(t *testing.T) {
	t.Parallel()
	workflowtest.Run(t, workflowtest.Impl{New: func(step workflow.Step, pending workflow.Pending) workflowtest.Harness {
		d := manual.New(manual.Config{Step: step, Pending: pending, Start: time.Unix(1_000_000, 0)})
		return workflowtest.Harness{Driver: d, Now: d.Now, Advance: d.Advance, Settle: d.Settle, Stop: func() {}}
	}})
}

func TestConcurrentSettleRunsAKeyOnce(t *testing.T) {
	t.Parallel()
	entered, release := make(chan struct{}), make(chan struct{})
	runs := 0
	step := func(context.Context, workflow.Key) (workflow.Next, error) {
		if runs++; runs == 1 {
			close(entered)
			<-release
		}
		return workflow.Next{}, nil
	}
	d := manual.New(manual.Config{Step: step, Pending: func(context.Context) ([]workflow.Key, error) { return nil, nil }})
	_ = d.Start(t.Context())
	_ = d.Signal(t.Context(), "a")
	var wg sync.WaitGroup
	wg.Go(d.Settle)
	<-entered
	d.Settle()
	close(release)
	wg.Wait()
	if runs != 1 {
		t.Fatalf("a second Settle during a run led to %d runs of the key, want 1", runs)
	}
}
