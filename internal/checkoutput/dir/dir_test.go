package dir_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.majorcontext.com/ward/internal/checkoutput"
	"go.majorcontext.com/ward/internal/checkoutput/dir"
	"go.majorcontext.com/ward/internal/checkoutput/outputtest"
)

func open(t *testing.T, o dir.Options) *dir.Store {
	t.Helper()
	s, err := dir.New(o)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestStore(t *testing.T) {
	t.Parallel()
	outputtest.Run(t, func(t *testing.T, budget int64, now func() time.Time) checkoutput.Store {
		return open(t, dir.Options{Dir: filepath.Join(t.TempDir(), "logs"), Budget: budget, Now: now})
	})
}

func TestReserveAndNames(t *testing.T) {
	t.Parallel()
	d, room := filepath.Join(t.TempDir(), "data["), int64(50_000)
	if err := os.Mkdir(d, 0o700); err != nil {
		t.Fatal(err)
	}
	o := dir.Options{Dir: d, Budget: 40_000, Reserve: 30_000, Free: func(string) (int64, error) { return room, nil }}
	part := filepath.Join(d, "tmp-1")
	if err := os.WriteFile(part, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s := open(t, o)
	if _, err := os.Stat(part); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the part of a crash stays: %v", err)
	}
	if err := s.Put(t.Context(), "r1", checkoutput.Output{Text: []byte("kept")}); err != nil {
		t.Fatal(err)
	}
	room = 30_010
	if err := s.Put(t.Context(), "r2", outputtest.Text(100)); !errors.Is(err, checkoutput.ErrNoRoom) {
		t.Errorf("a text that takes the reserve: %v", err)
	}
	if out, ok, err := open(t, o).Get(t.Context(), "r1"); !ok || err != nil || string(out.Text) != "kept" {
		t.Errorf("after a restart: %+v, %v, %v", out, ok, err)
	}
	room = 50_000
	for _, id := range []string{"r3", "r4"} {
		if err := s.Put(t.Context(), id, checkoutput.Output{Text: []byte("small")}); err != nil {
			t.Fatal(err)
		}
	}
	if list, err := os.ReadDir(d); err != nil || len(list) != 2 {
		t.Errorf("%d small files are in the budget, %v", len(list), err)
	}
	if err := os.WriteFile(filepath.Join(d, "r4.gz"), []byte("cut"), 0o600); err != nil {
		t.Fatal(err)
	}
	reads := make(chan error, 8)
	for range cap(reads) {
		go func() { _, _, err := s.Get(t.Context(), "r4"); reads <- err }()
	}
	for range cap(reads) {
		if err := <-reads; err != nil {
			t.Errorf("one of several readers of a damaged file: %v", err)
		}
	}
	_, found, err := s.Get(t.Context(), "r4")
	if has, herr := s.Has(t.Context(), "r4"); found || has || err != nil || herr != nil {
		t.Errorf("a damaged file: %v, %v, %v, %v", found, has, err, herr)
	}
	if err := s.Put(t.Context(), "../r1", checkoutput.Output{}); err == nil {
		t.Error("a name that leaves the directory was taken")
	}
}
