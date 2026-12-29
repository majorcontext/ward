package runnerdifftest_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"

	"go.majorcontext.com/ward/runnerdiff"
	"go.majorcontext.com/ward/runnerdiff/runnerdifftest"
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

// longNames has two trees whose directories differ in one small file and share one long name. Each read of a directory also
// gives the tree equal, which the walk does not visit.
type longNames struct {
	name  string
	equal []runnerdiff.Entry
}

func (l longNames) Trees(_ context.Context, sha string) (map[string][]runnerdiff.Entry, error) {
	if len(sha) == 1 {
		var dirs []runnerdiff.Entry
		for _, d := range "0123456789" {
			dirs = append(dirs, runnerdiff.Entry{Name: string(d), Mode: "40000", SHA: sha + string(d)})
		}
		return map[string][]runnerdiff.Entry{sha: dirs}, nil
	}
	return map[string][]runnerdiff.Entry{sha + "/": l.equal, sha: {{Name: l.name, Mode: "100644", SHA: "same"}, {Name: "f", Mode: "100644", SHA: sha}}}, nil
}

func (longNames) Blobs(_ context.Context, shas []string) ([][]byte, error) {
	return make([][]byte, len(shas)), nil
}

func TestAWalkCountsTheEntriesThatItHolds(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		size, equal int
		want        error
	}{{1 << 20, 1000, nil}, {8 << 20, 0, runnerdiff.ErrTooLarge}, {1, 120_000, runnerdiff.ErrTooLarge}} {
		src := longNames{strings.Repeat("n", c.size), make([]runnerdiff.Entry, c.equal)}
		if _, err := runnerdiff.ID(t.Context(), src, "a", "b", 0); !errors.Is(err, c.want) {
			t.Errorf("ID with names of %d bytes and %d equal entries: %v", c.size, c.equal, err)
		}
		if _, err := runnerdiff.Diff(t.Context(), src, "a", "b", runnerdiff.Default); !errors.Is(err, c.want) {
			t.Errorf("Diff with names of %d bytes and %d equal entries: %v", c.size, c.equal, err)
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
		"long paths":  {same, m.Store(runnerdifftest.Files{strings.Repeat("d/", 9000) + "f": "x"}), 0, "", runnerdiff.ErrTooLarge},
	} {
		if id, err := runnerdiff.ID(t.Context(), m, tc.base, tc.tree, tc.max); id != tc.want || !errors.Is(err, tc.err) {
			t.Errorf("%s: %q, %v", name, id, err)
		}
	}
}
