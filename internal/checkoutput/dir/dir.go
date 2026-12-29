// Package dir is a checkoutput.Store of compressed files in one directory.
package dir

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"go.majorcontext.com/ward/internal/checkoutput"
)

const (
	// minCharge is what a small file counts of the budget, so that the budget bounds the number of files too.
	minCharge = 16 << 10
	suffix    = ".gz"
	temp      = "tmp-"
	// omitted is the comment of a file: the bytes and the lines that are missing before its text.
	omitted = "%d %d"
)

var validID = regexp.MustCompile(`^[0-9A-Za-z_]{1,128}$`)

type Options struct {
	Dir string
	// Budget is the most bytes that the files hold together. A file counts as at least 16 KiB.
	Budget int64
	// Reserve is the free space of the disk that Put leaves for the state file and the clones.
	Reserve int64
	// Free returns the free bytes of the disk of a directory. Nil means that the store asks the system.
	Free func(dir string) (int64, error)
	Now  func() time.Time
}

type Store struct {
	o  Options
	mu sync.Mutex
}

var _ checkoutput.Store = (*Store)(nil)

// New makes the directory and removes the parts that a crash left.
func New(o Options) (*Store, error) {
	if o.Free == nil {
		o.Free = free
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if err := os.MkdirAll(o.Dir, 0o700); err != nil {
		return nil, err
	}
	list, err := os.ReadDir(o.Dir)
	if err != nil {
		return nil, err
	}
	for _, e := range list {
		if !strings.HasPrefix(e.Name(), temp) {
			continue
		}
		if err := os.Remove(filepath.Join(o.Dir, e.Name())); err != nil {
			return nil, err
		}
	}
	return &Store{o: o}, nil
}

func charge(size int64) int64 { return max(size, minCharge) }

func free(dir string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}

func (s *Store) path(id string) (string, error) {
	if !validID.MatchString(id) {
		return "", fmt.Errorf("checkoutput: %q is not the ID of a request", id)
	}
	return filepath.Join(s.o.Dir, id+suffix), nil
}

// files returns the stored files, oldest first.
func (s *Store) files() ([]fs.FileInfo, error) {
	list, err := os.ReadDir(s.o.Dir)
	if err != nil {
		return nil, err
	}
	var out []fs.FileInfo
	for _, e := range list {
		if !strings.HasSuffix(e.Name(), suffix) {
			continue
		}
		i, err := e.Info()
		if err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	slices.SortFunc(out, func(a, b fs.FileInfo) int {
		return cmp.Or(a.ModTime().Compare(b.ModTime()), strings.Compare(a.Name(), b.Name()))
	})
	return out, nil
}

func (s *Store) Put(_ context.Context, id string, out checkoutput.Output) error {
	path, err := s.path(id)
	if err != nil {
		return err
	}
	var packed bytes.Buffer
	z := gzip.NewWriter(&packed)
	z.Comment = fmt.Sprintf(omitted, out.OmittedBytes, out.OmittedLines)
	if _, err := z.Write(out.Text); err != nil {
		return err
	}
	if err := z.Close(); err != nil {
		return err
	}
	size := charge(int64(packed.Len()))
	s.mu.Lock()
	defer s.mu.Unlock()
	room, err := s.o.Free(s.o.Dir)
	if err != nil {
		return err
	}
	if size > s.o.Budget || room-size < s.o.Reserve {
		return checkoutput.ErrNoRoom
	}
	files, err := s.files()
	if err != nil {
		return err
	}
	used := size
	for _, f := range files {
		if f.Name() != filepath.Base(path) {
			used += charge(f.Size())
		}
	}
	for _, f := range files {
		if used <= s.o.Budget {
			break
		}
		if f.Name() == filepath.Base(path) {
			continue
		}
		if err := os.Remove(filepath.Join(s.o.Dir, f.Name())); err != nil {
			return err
		}
		used -= charge(f.Size())
	}
	return s.write(path, packed.Bytes())
}

func (s *Store) write(path string, b []byte) (err error) {
	f, err := os.CreateTemp(s.o.Dir, temp+"*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.Remove(f.Name()))
		}
	}()
	_, err = f.Write(b)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	now := s.o.Now()
	if err = os.Chtimes(f.Name(), now, now); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (s *Store) Get(_ context.Context, id string) (checkoutput.Output, bool, error) {
	path, err := s.path(id)
	if err != nil {
		return checkoutput.Output{}, false, err
	}
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return checkoutput.Output{}, false, nil
	}
	if err != nil {
		return checkoutput.Output{}, false, err
	}
	defer func() { _ = f.Close() }()
	out, err := unpack(f)
	var failed *fs.PathError
	if errors.As(err, &failed) {
		return checkoutput.Output{}, false, err
	}
	if err != nil {
		// A damaged file never becomes readable, and Has must not promise it. Another reader can remove it first.
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return checkoutput.Output{}, false, err
		}
		return checkoutput.Output{}, false, nil
	}
	return out, true, nil
}

func unpack(r io.Reader) (out checkoutput.Output, err error) {
	z, err := gzip.NewReader(r)
	if err != nil {
		return out, err
	}
	if _, err := fmt.Sscanf(z.Comment, omitted, &out.OmittedBytes, &out.OmittedLines); err != nil {
		return out, err
	}
	out.Text, err = io.ReadAll(z)
	return out, err
}

func (s *Store) Has(_ context.Context, id string) (bool, error) {
	path, err := s.path(id)
	if err != nil {
		return false, err
	}
	_, err = os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) Prune(_ context.Context, before time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	files, err := s.files()
	if err != nil {
		return 0, err
	}
	var n int64
	for _, f := range files {
		if !f.ModTime().Before(before) {
			break
		}
		if err := os.Remove(filepath.Join(s.o.Dir, f.Name())); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}
