package gitsyncer

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTrimKeepsTheBytesOfAClonethatItCannotRemove(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root removes a directory that it cannot write")
	}
	s := New(Config{DataDir: t.TempDir(), Repos: []string{"r"}, DiskBudget: 1})
	dir := s.clonePath("r")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "f"), make([]byte, 10), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if state, err := s.Trim(t.Context()); err == nil || state.Bytes != 10 || !state.OverBudget {
		t.Errorf("trim = %+v, %v, want an error, the 10 bytes that stayed, and over budget", state, err)
	}
}
