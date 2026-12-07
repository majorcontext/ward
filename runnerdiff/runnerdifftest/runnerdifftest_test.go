package runnerdifftest_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/majorcontext/ward/runnerdiff"
	"github.com/majorcontext/ward/runnerdiff/runnerdifftest"
)

func TestMemDiffMatchesTheCases(t *testing.T) {
	t.Parallel()
	m := runnerdifftest.NewMem()
	runnerdifftest.Run(t, func(_ *testing.T, f runnerdifftest.Files) string { return m.Store(f) }, func(ctx context.Context, base, tree string, lim runnerdiff.Limits) ([]byte, error) {
		return runnerdiff.Diff(ctx, m, base, tree, lim)
	})
}

func TestErrorTextIsExactForAWrappedBound(t *testing.T) {
	t.Parallel()
	for err, want := range map[error]string{
		fmt.Errorf("read blobs: %w", runnerdiff.ErrTooLarge): "diff too large",
		fmt.Errorf("x: %w", runnerdiff.ErrNoBase):            "the request has no base",
		errors.New("tree t1 is missing"):                     "diff failed: tree t1 is missing",
	} {
		if got := runnerdiff.ErrorText(err); got != want {
			t.Errorf("ErrorText(%v) = %q, want %q", err, got, want)
		}
	}
}
