package local_test

import (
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
