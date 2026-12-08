package fakeremote_test

import (
	"testing"

	"go.majorcontext.com/ward/internal/gitremote"
	"go.majorcontext.com/ward/internal/gitremote/fakeremote"
	"go.majorcontext.com/ward/internal/gitremote/remotetest"
)

func TestConformance(t *testing.T) {
	t.Parallel()
	remotetest.Run(t, remotetest.Impl{
		New: func(*testing.T) (gitremote.Remote, string) { return fakeremote.New(), "fake://remote" },
		Fail: func(_ *testing.T, k gitremote.Kind) (gitremote.Remote, string) {
			r := fakeremote.New()
			r.Fail("fake://down", k)
			return r, "fake://down"
		},
	})
}
