package gitsyncer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"github.com/majorcontext/ward/internal/syncer"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"
)

func (s *Syncer) clonesDir() string { return filepath.Join(s.cfg.DataDir, "clones") }

func (s *Syncer) clonePath(repo string) string {
	sum := sha256.Sum256([]byte(repo))
	return filepath.Join(s.clonesDir(), hex.EncodeToString(sum[:16])+".git")
}

// ensureClone returns the path of the bare clone of repo and creates it when it is missing. It marks the clone as used.
func (s *Syncer) ensureClone(ctx context.Context, repo string) (string, error) {
	path := s.clonePath(repo)
	if _, err := os.Stat(filepath.Join(path, "HEAD")); err != nil {
		if err := os.MkdirAll(s.clonesDir(), 0o755); err != nil {
			return "", err
		}
		if err := s.git.initBare(path); err != nil {
			return "", err
		}
	}
	now := s.cfg.Clock.Now()
	_ = os.Chtimes(path, now, now)
	return path, nil
}

func (s *Syncer) wipe(repo string) { _ = os.RemoveAll(s.clonePath(repo)) }

func dirSize(path string) int64 {
	var n int64
	_ = filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, err := d.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return n
}

type cloneInfo struct {
	repo string
	path string
	size int64
	used time.Time
}

// Trim checks disk use. It deletes idle clones past the idle time, then idle clones, least recently used first, until the cache
// fits its budget. A clone that a call uses stays.
func (s *Syncer) Trim(ctx context.Context) (syncer.CacheState, error) {
	byDir := map[string]string{}
	for _, repo := range s.cfg.Repos {
		byDir[filepath.Base(s.clonePath(repo))] = repo
	}
	var clones []cloneInfo
	var total int64
	var errs []error
	entries, err := os.ReadDir(s.clonesDir())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		errs = append(errs, err)
	}
	for _, d := range entries {
		path := filepath.Join(s.clonesDir(), d.Name())
		repo, configured := byDir[d.Name()]
		if !configured {
			if err := os.RemoveAll(path); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		info, err := d.Info()
		if err != nil {
			continue
		}
		c := cloneInfo{repo: repo, path: path, size: dirSize(path), used: info.ModTime()}
		clones = append(clones, c)
		total += c.size
	}
	now := s.cfg.Clock.Now()
	sort.Slice(clones, func(i, j int) bool { return clones[i].used.Before(clones[j].used) })
	remove := func(c cloneInfo) bool {
		lock := s.locks.get(c.repo)
		if !lock.TryLock() {
			return false
		}
		defer lock.Unlock()
		if err := os.RemoveAll(c.path); err != nil {
			errs = append(errs, err)
			return false
		}
		total -= c.size
		return true
	}
	var kept []cloneInfo
	for _, c := range clones {
		if now.Sub(c.used) > s.cfg.IdleTTL && remove(c) {
			continue
		}
		kept = append(kept, c)
	}
	for _, c := range kept {
		if total <= s.cfg.DiskBudget {
			break
		}
		remove(c)
	}
	return syncer.CacheState{Bytes: total, OverBudget: total > s.cfg.DiskBudget}, errors.Join(append(errs, ctx.Err())...)
}
