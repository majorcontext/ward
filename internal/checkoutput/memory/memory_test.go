package memory_test

import (
	"testing"
	"time"

	"go.majorcontext.com/ward/internal/checkoutput"
	"go.majorcontext.com/ward/internal/checkoutput/memory"
	"go.majorcontext.com/ward/internal/checkoutput/outputtest"
)

func TestStore(t *testing.T) {
	t.Parallel()
	outputtest.Run(t, func(_ *testing.T, budget int64, now func() time.Time) checkoutput.Store {
		return memory.New(budget, now)
	})
}
