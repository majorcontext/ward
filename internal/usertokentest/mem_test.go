package usertokentest_test

import (
	"testing"

	"go.majorcontext.com/ward/internal/identity/usertoken"
	"go.majorcontext.com/ward/internal/usertokentest"
)

func TestMem(t *testing.T) {
	t.Parallel()
	usertokentest.Run(t, func(*testing.T) usertoken.Store { return usertokentest.NewMem() })
}
