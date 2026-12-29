package container_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.majorcontext.com/ward/internal/runner/sandbox"
	"go.majorcontext.com/ward/internal/runner/sandbox/container"
)

// fakeEngine gives the path of an engine whose cp runs the shell text. The program is a file of the repository, because a
// program that a test writes cannot start while a process that another test forks still has it open.
func fakeEngine(t *testing.T, cp string) string {
	t.Helper()
	program, err := filepath.Abs("testdata/engine")
	if err != nil {
		t.Fatal(err)
	}
	engine := filepath.Join(t.TempDir(), "engine")
	if err := errors.Join(os.Symlink(program, engine), os.WriteFile(engine+".cp", []byte(cp), 0o600)); err != nil {
		t.Fatal(err)
	}
	return engine
}

func TestTheEngineKeepsNoLogOfACheck(t *testing.T) {
	t.Parallel()
	engine := fakeEngine(t, "")
	s, err := container.New(container.Config{Engine: engine, Image: "image"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Run(t.Context(), sandbox.Spec{Dir: t.TempDir(), Argv: []string{"true"}, Timeout: time.Minute, Output: io.Discard}); err != nil {
		t.Fatal(err)
	}
	if calls, err := os.ReadFile(engine + ".log"); err != nil || !strings.Contains(string(calls), " --log-driver none ") {
		t.Fatalf("engine calls: %s, %v", calls, err)
	}
}

func TestFillCacheEndsWithItsContext(t *testing.T) {
	t.Parallel()
	s, err := container.New(container.Config{Engine: fakeEngine(t, "sleep 5 2> /dev/null &"), Image: "image"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	if err := s.FillCache(ctx, t.TempDir()); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("a child that keeps the output open: %v", err)
	}
}

func TestFillCacheReadsTheCacheOfTheImage(t *testing.T) {
	t.Parallel()
	file := tar.Header{Name: "cache/go-mod/m/f", Typeflag: tar.TypeReg, Mode: 0o444, Size: 4}
	dirs := []tar.Header{{Name: "cache/", Typeflag: tar.TypeDir, Mode: 0o755}, {Name: "cache/go-mod/", Typeflag: tar.TypeDir, Mode: 0o555}, {Name: "cache/go-mod/m/", Typeflag: tar.TypeDir, Mode: 0o555}}
	for _, c := range []struct {
		name    string
		entries []tar.Header
		cut     int
		cp      string
		want    string
	}{
		{name: "files", entries: append(dirs, file)},
		{name: "link", cp: "echo a warning >&2", entries: append(dirs[:2:2], tar.Header{Name: "cache/go-mod/l", Linkname: "/etc", Typeflag: tar.TypeSymlink}, file), want: "go-mod/l in the cache of the image is not a file"},
		{name: "path out", entries: append(dirs[:1:1], tar.Header{Name: "cache/../f", Typeflag: tar.TypeReg}), want: "outside the cache"},
		{name: "cut stream", entries: append(dirs, file), cut: 1600, want: "unexpected EOF"},
		{name: "too large", entries: append(dirs[:1:1], tar.Header{Name: "cache/f", Typeflag: tar.TypeReg, Size: 8<<30 + 1}), want: "more than 1000000 files or 8589934592 bytes"},
		{name: "same name", entries: append(dirs[:1:1], tar.Header{Name: "cache/cache", Typeflag: tar.TypeDir}, tar.Header{Name: "cache/cache/f", Typeflag: tar.TypeReg})},
		{name: "a link", entries: []tar.Header{{Name: "cache", Linkname: "/opt", Typeflag: tar.TypeSymlink}}, want: "/cache in the image is not a directory"},
		{name: "empty", entries: dirs[:1:1], want: "/cache in the image is empty"},
		{name: "no cache", cp: "echo no such path >&2; exit 1", want: "no such path"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			w := tar.NewWriter(&buf)
			for _, h := range c.entries {
				if err := w.WriteHeader(&h); err != nil {
					t.Fatal(err)
				}
				if _, err := w.Write([]byte("text")[:min(h.Size, 4)]); err != nil {
					t.Fatal(err)
				}
			}
			if err := w.Close(); err != nil && c.name != "too large" {
				t.Fatal(err)
			}
			if c.cut > 0 {
				buf.Truncate(c.cut)
			}
			dir, engine := t.TempDir(), fakeEngine(t, c.cp+"\ncat \"$0.tar\"")
			if err := os.WriteFile(engine+".tar", buf.Bytes(), 0o600); err != nil {
				t.Fatal(err)
			}
			s, err := container.New(container.Config{Engine: engine, Image: "image"})
			if err != nil {
				t.Fatal(err)
			}
			err = s.FillCache(t.Context(), dir)
			if c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) || c.want == "" && err != nil {
				t.Errorf("FillCache: %v, want %q", err, c.want)
			}
			if c.name == "files" {
				path := filepath.Join(dir, "go-mod", "m")
				st, err := os.Stat(path)
				if got, _ := os.ReadFile(filepath.Join(path, "f")); err != nil || string(got) != "text" || st.Mode().Perm() != 0o777 {
					t.Errorf("file %q in a directory %v, %v", got, st, err)
				}
			}
			calls, _ := os.ReadFile(engine + ".log")
			line := strings.Split(strings.TrimSpace(string(calls)), "\n")
			name := strings.Fields(line[0])[2]
			if line[1] != "cp "+name+":/cache -" || line[len(line)-1] != "rm --force --volumes "+name {
				t.Errorf("engine calls:\n%s", calls)
			}
		})
	}
}
