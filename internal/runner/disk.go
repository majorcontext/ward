package runner

import (
	"cmp"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"
)

const (
	// DiskEvery is the shortest time between two looks at the disk.
	DiskEvery        = 3 * time.Second
	DefaultCheckDisk = 20 << 30
	// The reserves are the free space and the free inodes that the checks leave for the system of the host.
	diskReserve  = 1 << 30
	inodeReserve = 50_000
	diskEntries  = 2_000_000
	// diskDepth bounds the directories that a count holds open.
	diskDepth = 256
	diskBatch = 1024
	// diskShare is the time between two counts, in times of the last count, so that a tree of many files costs little.
	diskShare = 20
)

// diskError says why the runner stops a check.
type diskError string

func (e diskError) Error() string { return string(e) }

// holders are the checks whose directories exist, also the ones that ended and whose directories the runner still removes.
type holders struct {
	mu  sync.Mutex
	all []*leftovers
}

func (h *holders) add(l *leftovers) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.all = append(h.all, l)
}

func (h *holders) drop(l *leftovers) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.all = slices.DeleteFunc(h.all, func(o *leftovers) bool { return o == l })
}

// largest says that no other check holds more than l.
func (h *holders) largest(l *leftovers) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return l == slices.MaxFunc(h.all, func(a, b *leftovers) int { return cmp.Compare(a.used.Load(), b.used.Load()) })
}

// watchDisk stops a check with a diskError when its directories are over a limit, or when the disk is nearly full and no
// other check holds more of it. It returns when ctx ends.
func (r *Runner) watchDisk(ctx context.Context, stop context.CancelCauseFunc, left *leftovers) {
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Go(func() {
		for r.wait(ctx, DiskEvery) {
			// In the other order, a removal that ends between the two looks would stop a check for want of room that is there.
			if !r.disk.largest(left) {
				continue
			}
			if why := r.short(); why != "" {
				// The check is stopped for the room of the host and not for its own use, so it is no verdict of the check.
				stop(diskError("runner error: " + why))
				return
			}
		}
	})
	limit := cmp.Or(r.o.CheckDisk, DefaultCheckDisk)
	shut := map[inode]bool{}
	for next := time.Now(); ; {
		if start := time.Now(); !start.Before(next) {
			u := usage{ctx: ctx, left: left, limit: limit, linked: map[inode]bool{}, shut: map[inode]bool{}, wasShut: shut}
			for _, dir := range left.dirs {
				err := u.top(dir)
				if ctx.Err() != nil {
					return
				}
				if err != nil {
					stop(err)
					return
				}
			}
			left.used.Store(u.bytes)
			shut, next = u.shut, time.Now().Add(diskShare*time.Since(start))
		}
		if !r.wait(ctx, DiskEvery) {
			return
		}
	}
}

func (r *Runner) wait(ctx context.Context, d time.Duration) bool {
	select {
	case <-r.o.Clock.After(d):
		return true
	case <-ctx.Done():
		return false
	}
}

// short says what the file systems of the work and cache directories lack, or nothing.
func (r *Runner) short() string {
	for _, dir := range []string{r.o.WorkDir, r.o.CacheDir} {
		if dir != "" {
			if why := r.o.Short(dir); why != "" {
				return why
			}
		}
	}
	return ""
}

func short(dir string) string {
	var st syscall.Statfs_t
	if syscall.Statfs(dir, &st) != nil {
		return ""
	}
	if uint64(st.Bavail)*uint64(st.Bsize) < diskReserve {
		return fmt.Sprintf("the disk of the runner has less than %d MiB free", diskReserve>>20)
	}
	// A file system that makes inodes when it needs them says that it has none.
	if st.Files > 0 && uint64(st.Ffree) < inodeReserve {
		return fmt.Sprintf("the disk of the runner has less than %d inodes free", inodeReserve)
	}
	return ""
}

type inode struct{ dev, ino uint64 }

// usage counts what the directories of a running check hold. The check has the uid of the runner and changes them meanwhile.
type usage struct {
	ctx            context.Context
	left           *leftovers
	bytes, limit   int64
	entries, depth int
	linked         map[inode]bool
	// shut holds the directories that the check closed to its own uid, and wasShut those of the last count.
	shut, wasShut map[inode]bool
	// opened is above zero below a directory that this count opened.
	opened int
}

func (u *usage) top(dir string) error {
	parent, err := os.OpenRoot(filepath.Dir(dir))
	if err != nil {
		return nil
	}
	defer func() { _ = parent.Close() }()
	st, err := parent.Lstat(filepath.Base(dir))
	if err != nil {
		return nil
	}
	return u.dir(parent, st)
}

func (u *usage) dir(parent *os.Root, st fs.FileInfo) error {
	if u.depth++; u.depth > diskDepth {
		return diskError(fmt.Sprintf("the work or cache directory of the check has more than %d levels of directories", diskDepth))
	}
	defer func() { u.depth-- }()
	name, mode := st.Name(), st.Mode()
	if mode.Perm()&0o500 != 0o500 {
		id := inodeOf(st)
		u.shut[id] = true
		// A test of a check can close a directory for a moment and expect that it stays closed. One that stays closed would
		// hide what it holds.
		if !u.wasShut[id] && u.opened == 0 || parent.Chmod(name, mode|0o500) != nil {
			return nil
		}
		u.opened++
		defer func() {
			u.opened--
			if now, err := parent.Lstat(name); err == nil && now.Mode() == mode|0o500 {
				_ = parent.Chmod(name, mode)
			}
		}()
	}
	// The dot makes the open fail for everything but a directory. The open of a pipe would wait for a writer.
	dir, err := parent.OpenRoot(name + "/.")
	if err != nil {
		return nil
	}
	defer func() { _ = dir.Close() }()
	f, err := dir.Open(".")
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	for {
		entries, err := f.ReadDir(diskBatch)
		for _, e := range entries {
			if err := u.entry(dir, e.Name()); err != nil {
				return err
			}
		}
		if u.bytes > u.left.used.Load() {
			u.left.used.Store(u.bytes)
		}
		if err != nil {
			return nil
		}
	}
}

func inodeOf(st fs.FileInfo) inode {
	sys := st.Sys().(*syscall.Stat_t)
	return inode{uint64(sys.Dev), sys.Ino}
}

func (u *usage) entry(dir *os.Root, name string) error {
	if err := u.ctx.Err(); err != nil {
		return err
	}
	if u.entries++; u.entries > diskEntries {
		return diskError(fmt.Sprintf("the work and cache directories of the check hold more than %d files and directories", diskEntries))
	}
	st, err := dir.Lstat(name)
	if err != nil {
		return nil
	}
	sys := st.Sys().(*syscall.Stat_t)
	id := inodeOf(st)
	if !u.linked[id] {
		u.bytes += sys.Blocks * 512
	}
	if u.bytes > u.limit {
		return diskError(fmt.Sprintf("the check used more than %d MiB in its work and cache directories", u.limit>>20))
	}
	if st.IsDir() {
		return u.dir(dir, st)
	}
	if sys.Nlink > 1 {
		u.linked[id] = true
	}
	return nil
}
