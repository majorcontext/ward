package runner

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func newUsage(t *testing.T) *usage {
	return &usage{ctx: t.Context(), left: &leftovers{}, limit: 1 << 40, linked: map[inode]bool{}, shut: map[inode]bool{}, wasShut: map[inode]bool{}}
}

func TestACountDoesNotWaitForAPipeThatReplacedADirectory(t *testing.T) {
	t.Parallel()
	top := t.TempDir()
	name := filepath.Join(top, "d")
	if err := os.Mkdir(name, 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := os.Lstat(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(name, 0o644); err != nil {
		t.Fatal(err)
	}
	parent, err := os.OpenRoot(top)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = parent.Close() }()
	if err := newUsage(t).dir(parent, st); err != nil {
		t.Fatal(err)
	}
}

func TestACountStopsWhenTheCheckEnds(t *testing.T) {
	t.Parallel()
	top := t.TempDir()
	for _, name := range []string{"a", "b", "c"} {
		if err := os.Mkdir(filepath.Join(top, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	u := newUsage(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	u.ctx = ctx
	if err := u.top(top); !errors.Is(err, context.Canceled) || u.entries != 0 {
		t.Fatalf("the count visited %d entries, %v", u.entries, err)
	}
}

func TestTheSecondCountFindsWhatNestedClosedDirectoriesHold(t *testing.T) {
	t.Parallel()
	top := t.TempDir()
	outer := filepath.Join(top, "a")
	inner := filepath.Join(outer, "b")
	if err := os.MkdirAll(inner, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inner, "f"), make([]byte, 1<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = os.Chmod(outer, 0o755), os.Chmod(inner, 0o755) })
	for _, dir := range []string{inner, outer} {
		if err := os.Chmod(dir, 0o300); err != nil {
			t.Fatal(err)
		}
	}
	first, second := newUsage(t), newUsage(t)
	err := first.top(top)
	second.wasShut = first.shut
	if err := errors.Join(err, second.top(top)); err != nil || first.bytes >= 1<<20 || second.bytes < 1<<20 {
		t.Fatalf("the counts found %d and %d bytes, %v", first.bytes, second.bytes, err)
	}
	if st, err := os.Stat(outer); err != nil || st.Mode().Perm() != 0o300 {
		t.Fatalf("the count left the directory as %v, %v", st, err)
	}
}

func TestACountCountsAFileOfManyNamesOnce(t *testing.T) {
	t.Parallel()
	top := t.TempDir()
	if err := os.WriteFile(filepath.Join(top, "a"), make([]byte, 1<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"b", "c"} {
		if err := os.Link(filepath.Join(top, "a"), filepath.Join(top, name)); err != nil {
			t.Fatal(err)
		}
	}
	u := newUsage(t)
	if err := u.top(top); err != nil || u.bytes < 1<<20 || u.bytes >= 2<<20 {
		t.Fatalf("the count found %d bytes, %v", u.bytes, err)
	}
}

func TestTheLargestCheckIsTheOneThatHoldsMost(t *testing.T) {
	t.Parallel()
	var h holders
	a, b := &leftovers{}, &leftovers{}
	a.used.Store(1)
	b.used.Store(2)
	h.add(a)
	h.add(b)
	if h.largest(a) || !h.largest(b) {
		t.Fatal("the smaller check counts as the largest")
	}
	b.remove(slog.New(slog.DiscardHandler))
	if !h.largest(a) {
		t.Fatal("a check with no directories still counts")
	}
	b.used.Store(2)
	h.drop(b)
	if !h.largest(a) {
		t.Fatal("a check that is gone still counts")
	}
}
