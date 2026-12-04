package workflowtest_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/majorcontext/ward/internal/workflow"
	"github.com/majorcontext/ward/internal/workflow/workflowtest"
)

type epochKey struct{}

type arena struct {
	mu     sync.Mutex
	fenced bool
	drain  bool
	queue  bool
	delay  bool
	epoch  map[workflow.Key]int64
	cancel map[workflow.Key]context.CancelFunc
	done   map[workflow.Key]chan struct{}
	vals   map[workflow.Key]string
}

type instance struct {
	a    *arena
	step workflow.Step
	ctx  context.Context
	wg   sync.WaitGroup
}

func (i *instance) Start(ctx context.Context) error { i.ctx = ctx; return nil }

func (i *instance) Wait() { i.wg.Wait() }

func (i *instance) Signal(_ context.Context, k workflow.Key) error {
	i.a.mu.Lock()
	ctx, cancel := context.WithCancel(context.WithValue(i.ctx, epochKey{}, i.a.epoch[k]))
	i.a.cancel[k] = cancel
	prev := i.a.done[k]
	done := make(chan struct{})
	i.a.done[k] = done
	i.a.mu.Unlock()
	i.wg.Go(func() {
		defer close(done)
		if i.a.queue && prev != nil {
			<-prev
		}
		if i.a.delay {
			time.Sleep(time.Second) //lint:allow wallclock the reference runs inside the bubble of the suite
		}
		_, _ = i.step(ctx, k)
	})
	return nil
}

func (a *arena) shared(fenced, drain, queue, delay bool) workflowtest.Shared {
	a.fenced, a.drain, a.queue = fenced, drain, queue
	a.delay = delay
	return workflowtest.Shared{
		New: func(step workflow.Step, _ workflow.Pending) (workflow.Handle, workflow.Handle) {
			a.epoch, a.cancel, a.done, a.vals = map[workflow.Key]int64{}, map[workflow.Key]context.CancelFunc{}, map[workflow.Key]chan struct{}{}, map[workflow.Key]string{}
			return &instance{a: a, step: step}, &instance{a: a, step: step}
		},
		Take: func(k workflow.Key, _ workflow.Handle) {
			a.mu.Lock()
			a.epoch[k]++
			if c := a.cancel[k]; c != nil {
				c()
			}
			done := a.done[k]
			a.mu.Unlock()
			if a.drain && done != nil {
				<-done
			}
		},
		Write: func(ctx context.Context, k workflow.Key, v string) error {
			a.mu.Lock()
			defer a.mu.Unlock()
			if e, _ := ctx.Value(epochKey{}).(int64); a.fenced && e != a.epoch[k] {
				return errors.New("stale")
			}
			a.vals[k] = v
			return nil
		},
		Read: func(k workflow.Key) string {
			a.mu.Lock()
			defer a.mu.Unlock()
			return a.vals[k]
		},
	}
}

func newArena() *arena {
	return &arena{epoch: map[workflow.Key]int64{}, cancel: map[workflow.Key]context.CancelFunc{}, done: map[workflow.Key]chan struct{}{}, vals: map[workflow.Key]string{}}
}

func TestArenasThatKeepTheContractMeetTheSharedSuite(t *testing.T) {
	t.Parallel()
	for name, impl := range map[string]workflowtest.Shared{
		"fenced, draining":   newArena().shared(true, true, false, false),
		"unfenced, draining": newArena().shared(false, true, false, false),
		"fenced, queued":     newArena().shared(true, false, true, false),
		"unfenced, queued":   newArena().shared(false, false, true, false),
	} {
		t.Run(name, func(t *testing.T) { workflowtest.RunShared(t, impl) })
	}
}

func TestArenasThatBreakTheContractFailTheSharedSuite(t *testing.T) {
	t.Parallel()
	if got := workflowtest.SharedVerdicts(t, newArena().shared(false, false, false, false)); got["DelayedOldWriteDoesNotApply"] == nil {
		t.Errorf("verdicts of the unfenced arena = %v, want the delayed write to fail", got)
	}
	if got := workflowtest.SharedVerdicts(t, newArena().shared(true, false, false, true)); got["OwnershipLossEndsTheOldRun"] == nil {
		t.Errorf("verdicts of the fenced arena that dispatches after a timer without joining = %v, want the ownership loss to fail", got)
	}
	if got := workflowtest.SharedVerdicts(t, newArena().shared(true, false, false, false)); got["OwnershipLossEndsTheOldRun"] == nil {
		t.Errorf("verdicts of the fenced arena that does not join = %v, want the ownership loss to fail", got)
	}
}
