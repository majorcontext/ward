package gitsyncer_test

import (
	"bytes"
	"fmt"
	"github.com/majorcontext/ward/internal/syncer"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/majorcontext/ward/internal/syncer/gitsyncer"
	"github.com/majorcontext/ward/internal/syncer/syncertest"
)

type world struct {
	t                    *testing.T
	dir, work            string
	sourceURL, remoteURL string
	n                    int
}

func (w *world) git(dir, stdin string, args ...string) string {
	w.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Stdin = dir, strings.NewReader(stdin)
	cmd.Env = append(os.Environ(), "HOME="+w.dir, "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		w.t.Fatalf("git %v: %v: %s", args, err, stderr.String())
	}
	return strings.TrimSpace(out.String())
}

func newWorld(t *testing.T) syncertest.World {
	dir := t.TempDir()
	w := &world{t: t, dir: dir, work: filepath.Join(dir, "work")}
	for _, name := range []string{"source", "remote"} {
		p := filepath.Join(dir, name)
		w.git(dir, "", "init", "-q", "--bare", p)
		w.git(p, "", "config", "uploadpack.allowAnySHA1InWant", "true")
	}
	w.git(dir, "", "init", "-q", w.work)
	w.sourceURL, w.remoteURL = "file://"+filepath.Join(dir, "source"), "file://"+filepath.Join(dir, "remote")
	return w
}

func (w *world) Syncer() syncer.Syncer {
	return gitsyncer.New(gitsyncer.Config{DataDir: w.t.TempDir(), Repos: []string{"r"}})
}

func (w *world) BreakRemote() {
	if err := os.RemoveAll(filepath.Join(w.dir, "remote")); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) SourceURL() string     { return w.sourceURL }
func (w *world) RemoteURL() string     { return w.remoteURL }
func (w *world) ObjectsPerCommit() int { return 3 }

func (w *world) Commit(parents ...string) string {
	w.n++
	blob := w.git(w.work, fmt.Sprint(w.n), "hash-object", "-w", "--stdin")
	tree := w.git(w.work, "100644 blob "+blob+"\tf\n", "mktree")
	args := []string{"commit-tree", tree, "-m", fmt.Sprint(w.n)}
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	return w.git(w.work, "", args...)
}

func (w *world) Publish(url, ref, commit string) {
	w.git(w.work, "", "push", "-q", "--force", url, commit+":"+ref)
}

func (w *world) Refs(url string) map[string]string {
	out := map[string]string{}
	for line := range strings.Lines(w.git(w.work, "", "ls-remote", url)) {
		if f := strings.Fields(line); len(f) == 2 && f[1] != "HEAD" {
			out[f[1]] = f[0]
		}
	}
	return out
}

func TestGitSyncerConforms(t *testing.T) {
	t.Parallel()
	syncertest.Run(t, newWorld)
}

func TestTrimReturnsTheErrorOfTheDirectoryRead(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "clones"), nil, 0o600)
	if _, err := gitsyncer.New(gitsyncer.Config{DataDir: dir}).Trim(t.Context()); err == nil {
		t.Error("trim of a cache that cannot be read returned no error")
	}
}
