package serve_test

import (
	"os"
	"testing"

	"go.majorcontext.com/ward/internal/wardtest"
)

type harness struct{ *wardtest.Harness }

func newHarness(t *testing.T) *harness {
	t.Helper()
	t.Parallel()
	return &harness{wardtest.New(t)}
}

func TestMain(m *testing.M) { os.Exit(wardtest.Main(m)) }
