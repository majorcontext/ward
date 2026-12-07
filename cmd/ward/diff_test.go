package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/majorcontext/ward/internal/runner"
	"github.com/majorcontext/ward/runnerproto"
)

func TestRunnerDiffAppliesToTheBaseAndGivesTheTreeOfTheChange(t *testing.T) {
	h := newLandHarness(t)
	long := strings.Repeat("line\n", 40)
	before := map[string]string{"a.txt": long + "old\n" + long, "gone.txt": "gone\n", "keep/b.txt": "b\n", "keep/sub/c.txt": "c\n", "file-to-dir": "f\n", "file-to-link": "f\n", "link-to-file": "symlink:a.txt"}
	after := map[string]string{"a.txt": long + "new\n" + long + "tail\n", "keep/b.txt": "b\n", "keep/sub/c.txt": "c2\n", "added/d.txt": "d\n", "file-to-dir/e.txt": "e\n", "file-to-link": "symlink:a.txt", "link-to-file": "l\n"}
	base := h.commitOn(h.mainTip(), before, "before")
	head := h.commitOn(base, after, "after")
	grant := func(context.Context) (string, error) { return h.motte.ReadGrant(t, h.repo), nil }
	patch, err := runner.MotteFetcher{URL: h.motte.URL}.Diff(t.Context(), runnerproto.Request{BaseTree: h.treeOf(base), Tree: h.treeOf(head)}, grant, runner.DefaultDiffLimit)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, content := range before {
		writeFile(t, filepath.Join(dir, name), content)
	}
	cmd := exec.Command("git", "apply", "--unsafe-paths", "-")
	cmd.Dir, cmd.Stdin = dir, strings.NewReader(string(patch))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git apply: %v %s\n%s", err, out, patch)
	}
	got := map[string]string{}
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := os.ReadFile(p)
			if target, err := os.Readlink(p); err == nil {
				b = []byte("symlink:" + target)
			}
			rel, _ := filepath.Rel(dir, p)
			got[rel] = string(b)
		}
		return err
	})
	if len(got) != len(after) {
		t.Fatalf("files after the patch = %v, want %v", got, after)
	}
	for name, content := range after {
		if got[name] != content {
			t.Fatalf("%s = %q, want %q\n%s", name, got[name], content, patch)
		}
	}
	empties := map[string]string{}
	for i := range 64 {
		empties[fmt.Sprintf("e/%d", i)] = ""
	}
	gone := h.commitOn(base, empties, "empty files")
	siblings := h.commitOn(gone, h.with(gone, "e/new", "n\n"), "one more file")
	if d, err := (runner.MotteFetcher{URL: h.motte.URL}).Diff(t.Context(), runnerproto.Request{BaseTree: h.treeOf(gone), Tree: h.treeOf(siblings)}, grant, 4096); err != nil || !strings.Contains(string(d), "+n") {
		t.Errorf("one new file among 64 unchanged ones under a small limit: %q, %v", d, err)
	}
	for name, c := range map[string]struct {
		from, to string
		limit    int64
		want     string
	}{
		"blobs over the limit":            {base, head, 64, runner.ErrDiffTooLarge.Error()},
		"many empty files over the limit": {gone, base, 4096, runner.ErrDiffTooLarge.Error()},
		"a path that needs quoting":       {base, h.commitOn(base, map[string]string{"a\nb": "x\n"}, "newline"), runner.DefaultDiffLimit, "needs quoting"},
	} {
		if _, err := (runner.MotteFetcher{URL: h.motte.URL}).Diff(t.Context(), runnerproto.Request{BaseTree: h.treeOf(c.from), Tree: h.treeOf(c.to)}, grant, c.limit); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if target, ok := strings.CutPrefix(content, "symlink:"); ok {
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
