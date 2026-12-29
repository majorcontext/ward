package fake_test

import (
	"testing"

	"go.majorcontext.com/ward/internal/runner/sandbox"
	"go.majorcontext.com/ward/internal/runner/sandbox/fake"
	"go.majorcontext.com/ward/internal/runner/sandbox/sandboxtest"
)

func TestConformance(t *testing.T) {
	t.Parallel()
	cache := sandboxtest.ImageCache(t)
	sandboxtest.Run(t, sandboxtest.Impl{Isolation: "", New: func(*testing.T) sandbox.Sandbox { return fake.Sandbox{ImageCache: cache} }})
}
