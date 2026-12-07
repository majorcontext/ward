package runnerdifftest_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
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

func TestIDOfTheCaseIsTheHashOfItsRecords(t *testing.T) {
	t.Parallel()
	m := runnerdifftest.NewMem()
	c := runnerdifftest.IDCase
	sum := sha256.Sum256([]byte(strings.Join(c.Records, "")))
	id, err := runnerdiff.ID(t.Context(), m, m.Store(c.Before), m.Store(c.After), 0)
	if err != nil || id != c.ID || hex.EncodeToString(sum[:]) != c.ID {
		t.Fatalf("ID = %s, %v; records hash to %x; want %s", id, err, sum, c.ID)
	}
	empty := sha256.Sum256(nil)
	same := m.Store(c.Before)
	for name, tc := range map[string]struct {
		base, tree string
		max        int
		want       string
		err        error
	}{
		"equal trees": {same, same, 0, hex.EncodeToString(empty[:]), nil},
		"no base":     {"", same, 0, "", runnerdiff.ErrNoBase},
		"over bound":  {m.Store(c.Before), m.Store(c.After), 4, "", runnerdiff.ErrTooLarge},
	} {
		if id, err := runnerdiff.ID(t.Context(), m, tc.base, tc.tree, tc.max); id != tc.want || !errors.Is(err, tc.err) {
			t.Errorf("%s: %q, %v", name, id, err)
		}
	}
}
