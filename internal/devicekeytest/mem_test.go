package devicekeytest_test

import (
	"testing"

	"go.majorcontext.com/ward/internal/devicekeytest"
	"go.majorcontext.com/ward/internal/identity/devicekey"
)

func TestMem(t *testing.T) {
	t.Parallel()
	devicekeytest.Run(t, func(*testing.T) devicekey.Store { return &devicekeytest.Mem{} })
}
