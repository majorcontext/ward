package container

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"go.majorcontext.com/ward/internal/procgroup"
	"go.majorcontext.com/ward/internal/runner/sandbox"
)

const (
	unpackFiles = 16
	// unpackBuffer is the largest file that is held in memory, so that many small files are written at one time.
	unpackBuffer = 1 << 20
)

// FillCache reads the cache from a container that never starts, so no code of the image runs.
func (s *Sandbox) FillCache(ctx context.Context, dir string) error {
	name := newName()
	defer s.remove(ctx, name)
	if err := s.engine(ctx, io.Discard, "create", "--name", name, "--network", "none", s.cfg.Image, "true"); err != nil {
		return err
	}
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	// A child of the engine command can keep the pipe open after the command ended.
	defer context.AfterFunc(ctx, func() { _ = r.SetReadDeadline(time.Unix(1, 0)) })()
	unpacked := make(chan error, 1)
	go func() {
		defer func() { _ = r.Close() }()
		unpacked <- unpack(r, dir)
	}()
	err = s.engine(ctx, w, "cp", name+":"+sandbox.CacheMount, "-")
	_ = w.Close()
	return errors.Join(<-unpacked, err)
}

func (s *Sandbox) engine(ctx context.Context, stdout io.Writer, args ...string) error {
	var last lastBytes
	cmd := exec.Command(s.cfg.Engine, args...)
	cmd.Stdout, cmd.Stderr = stdout, &last
	if err := procgroup.Run(ctx, cmd, nil); err != nil {
		return fmt.Errorf("%s %s: %w: %s", s.cfg.Engine, args[0], err, last.String())
	}
	return nil
}

// unpack writes a tar stream of the directory CacheMount into dir. A file gets the time of the copy and not the time of the
// stream, because Go deletes the entries of its build cache that are older than 5 days.
func unpack(r io.Reader, dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	var files errgroup.Group
	files.SetLimit(unpackFiles)
	entries, size := 0, int64(0)
	err = readEntries(r, func(name string, h *tar.Header, content io.Reader) error {
		entries, size = entries+1, size+h.Size
		switch {
		case entries > sandbox.MaxCacheFiles || size > sandbox.MaxCacheBytes:
			return fmt.Errorf("the cache of the image has more than %d files or %d bytes", sandbox.MaxCacheFiles, int64(sandbox.MaxCacheBytes))
		case h.Typeflag == tar.TypeDir:
			return errors.Join(root.Mkdir(name, 0o777), root.Chmod(name, 0o777))
		case h.Typeflag != tar.TypeReg:
			return fmt.Errorf("%s in the cache of the image is not a file or a directory", name)
		case h.Size > unpackBuffer:
			return writeFile(root, name, h.FileInfo().Mode(), content)
		}
		b := make([]byte, h.Size)
		if _, err := io.ReadFull(content, b); err != nil {
			return err
		}
		files.Go(func() error { return writeFile(root, name, h.FileInfo().Mode(), bytes.NewReader(b)) })
		return nil
	})
	if err == nil && entries == 0 {
		err = fmt.Errorf("%s in the image is empty", sandbox.CacheMount)
	}
	return errors.Join(err, files.Wait())
}

func readEntries(r io.Reader, entry func(name string, h *tar.Header, content io.Reader) error) error {
	top := path.Base(sandbox.CacheMount)
	in := tar.NewReader(r)
	h, err := in.Next()
	if err != nil {
		return fmt.Errorf("the cache of the image: %w", err)
	}
	if h.Typeflag != tar.TypeDir || path.Clean(h.Name) != top {
		return fmt.Errorf("%s in the image is not a directory", sandbox.CacheMount)
	}
	for {
		h, err := in.Next()
		if errors.Is(err, io.EOF) {
			_, err = io.Copy(io.Discard, r)
			return err
		}
		if err != nil {
			return err
		}
		name, ok := strings.CutPrefix(path.Clean(h.Name), top+"/")
		if !ok {
			return fmt.Errorf("%s is outside the cache of the image", h.Name)
		}
		if err := entry(name, h, in); err != nil {
			return err
		}
	}
}

func writeFile(root *os.Root, name string, mode os.FileMode, r io.Reader) error {
	mode = 0o666 | mode&0o111
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r)
	return errors.Join(err, f.Chmod(mode), f.Close())
}
