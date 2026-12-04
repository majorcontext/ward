package local_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/majorcontext/ward/internal/workflow"
	"github.com/majorcontext/ward/internal/workflow/local"
	"github.com/majorcontext/ward/internal/workflow/workflowtest"
)

func TestConformance(t *testing.T) {
	t.Parallel()
	workflowtest.Run(t, workflowtest.Impl{New: func(step workflow.Step, pending workflow.Pending) workflowtest.Harness {
		d := local.New(local.Config{Step: step, Pending: pending})
		return workflowtest.Harness{
			Driver:  d,
			Now:     time.Now,
			Advance: func(by time.Duration) { time.Sleep(by); synctest.Wait() }, //lint:allow wallclock the suite runs every case in a synctest bubble
			Settle:  synctest.Wait,
			Stop:    d.Wait,
		}
	}})
}

type endsAfterOne struct {
	context.Context
	calls atomic.Int32
}

func (c *endsAfterOne) Err() error {
	if c.calls.Add(1) > 1 {
		return context.Canceled
	}
	return nil
}

func TestStartThatFailsHasJoinedEveryRunItLaunched(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		d := local.New(local.Config{
			Step:    func(context.Context, workflow.Key) (workflow.Next, error) { return workflow.Next{}, nil },
			Pending: func(context.Context) ([]workflow.Key, error) { return []workflow.Key{"a", "b"}, nil },
		})
		if err := d.Start(&endsAfterOne{Context: context.Background()}); !errors.Is(err, workflow.ErrStopped) {
			t.Fatalf("Start = %v, want ErrStopped", err)
		}
		if n := d.Active(); n != 0 {
			t.Fatalf("Start returned with %d runs still active", n)
		}
	})
}
