package runner

import (
	"crypto/rand"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
)

const (
	// removeDepth bounds the directories that a removal holds open, because other checks need open files too.
	removeDepth = 32
	removeBatch = 1024
)

// leftovers holds the directories of one check. The runner removes them while it posts the result: the check
// decides how long a removal takes, and ward decides how long a post takes.
type leftovers struct {
	dirs []string
	// used is what the last count found, or more when a count that runs found more.
	used    atomic.Int64
	removal sync.WaitGroup
}

// makeDir makes an empty directory in parent that a check may write.
func (l *leftovers) makeDir(parent string) (string, error) {
	dir, err := os.MkdirTemp(parent, "check-")
	if err != nil {
		return "", err
	}
	l.dirs = append(l.dirs, dir)
	return dir, os.Chmod(dir, 0o777)
}

func (l *leftovers) remove(log *slog.Logger) {
	for _, dir := range l.dirs {
		if err := removeTree(dir); err != nil {
			log.Error("directory of a check not removed", "dir", dir, "error", err.Error())
		}
	}
	l.dirs = nil
	l.used.Store(0)
}

// remover deletes what a check left in top, once no process of the check runs. A check can leave directories that it made
// read-only, such as those of the Go module cache, and nest them deeper than a path can name.
type remover struct {
	top    *os.Root
	prefix string
	moved  int
}

func removeTree(dir string) error {
	_ = os.Chmod(dir, 0o700)
	top, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = top.Close() }()
	r := remover{top: top, prefix: ".remove-" + rand.Text() + "-"}
	if err := r.empty(top, "", 0); err != nil {
		return err
	}
	return os.Remove(dir)
}

// empty deletes the entries of dir, which is at path below the top. It moves a directory at removeDepth to the top, where
// a later batch finds it. One entry that stays does not keep the others: a full disk may need their space for a move.
func (r *remover) empty(dir *os.Root, path string, depth int) error {
	for {
		entries, err := readBatch(dir)
		if err != nil {
			return err
		}
		gone, failed := 0, error(nil)
		for _, e := range entries {
			name := e.Name()
			switch {
			case !e.IsDir():
				err = dir.Remove(name)
			case depth == removeDepth:
				_ = dir.Chmod(name, 0o700)
				r.moved++
				err = r.top.Rename(path+name, fmt.Sprint(r.prefix, r.moved))
			default:
				err = r.remove(dir, name, path+name+"/", depth+1)
			}
			if err != nil {
				failed = err
				continue
			}
			gone++
		}
		if gone == 0 {
			return failed
		}
	}
}

func (r *remover) remove(parent *os.Root, name, path string, depth int) error {
	_ = parent.Chmod(name, 0o700)
	dir, err := parent.OpenRoot(name)
	if err != nil {
		return err
	}
	err = r.empty(dir, path, depth)
	_ = dir.Close()
	if err != nil {
		return err
	}
	return parent.Remove(name)
}

// readBatch reads the first entries of dir. It opens the directory again each time, because a delete moves the position.
func readBatch(dir *os.Root) ([]os.DirEntry, error) {
	f, err := dir.Open(".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	entries, err := f.ReadDir(removeBatch)
	if err == io.EOF {
		err = nil
	}
	return entries, err
}
