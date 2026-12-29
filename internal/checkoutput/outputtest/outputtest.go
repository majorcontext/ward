// Package outputtest is the conformance suite of checkoutput.Store.
package outputtest

import (
	"errors"
	"math/rand/v2"
	"testing"
	"time"

	"go.majorcontext.com/ward/internal/checkoutput"
)

// Text returns an output of n bytes that do not compress to less than half.
func Text(n int) checkoutput.Output {
	r := rand.New(rand.NewPCG(1, uint64(n)))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(' ' + r.IntN(95))
	}
	return checkoutput.Output{Text: b}
}

// Run checks a store that newStore makes with a budget in bytes and a clock.
func Run(t *testing.T, newStore func(t *testing.T, budget int64, now func() time.Time) checkoutput.Store) {
	clock := func() (func() time.Time, func(time.Duration)) {
		at := time.Unix(1_700_000_000, 0)
		return func() time.Time { return at }, func(d time.Duration) { at = at.Add(d) }
	}
	has := func(t *testing.T, s checkoutput.Store, id string, want bool) {
		t.Helper()
		got, err := s.Has(t.Context(), id)
		_, found, gerr := s.Get(t.Context(), id)
		if err != nil || gerr != nil || got != want || found != want {
			t.Errorf("%s: Has = %v, %v; Get found = %v, %v; want %v", id, got, err, found, gerr, want)
		}
	}
	t.Run("replace", func(t *testing.T) {
		t.Parallel()
		now, _ := clock()
		s := newStore(t, 1<<20, now)
		has(t, s, "r1", false)
		for i, text := range []string{"first", "", "second\n"} {
			in := checkoutput.Output{Text: []byte(text), OmittedBytes: int64(i) << 33, OmittedLines: int64(i)}
			if err := s.Put(t.Context(), "r1", in); err != nil {
				t.Fatal(err)
			}
			if got, ok, err := s.Get(t.Context(), "r1"); err != nil || !ok || string(got.Text) != text || got.OmittedBytes != in.OmittedBytes || got.OmittedLines != in.OmittedLines {
				t.Errorf("Get = %+v, %v, %v; want %+v", got, ok, err, in)
			}
		}
	})
	t.Run("budget", func(t *testing.T) {
		t.Parallel()
		now, step := clock()
		s := newStore(t, 90_000, now)
		for _, id := range []string{"r1", "r2", "r1", "r3"} {
			if err := s.Put(t.Context(), id, Text(40_000)); err != nil {
				t.Fatal(err)
			}
			step(time.Second)
		}
		has(t, s, "r2", false)
		has(t, s, "r1", true)
		has(t, s, "r3", true)
		if err := s.Put(t.Context(), "r4", Text(120_000)); !errors.Is(err, checkoutput.ErrNoRoom) {
			t.Errorf("a text over the budget: %v", err)
		}
		has(t, s, "r1", true)
	})
	t.Run("prune", func(t *testing.T) {
		t.Parallel()
		now, step := clock()
		s := newStore(t, 1<<20, now)
		for _, id := range []string{"r1", "r2"} {
			if err := s.Put(t.Context(), id, Text(10)); err != nil {
				t.Fatal(err)
			}
			step(time.Hour)
		}
		if n, err := s.Prune(t.Context(), now().Add(-time.Hour)); n != 1 || err != nil {
			t.Errorf("Prune = %d, %v", n, err)
		}
		has(t, s, "r1", false)
		has(t, s, "r2", true)
	})
}
