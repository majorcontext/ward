package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"go.majorcontext.com/ward/internal/check"
)

const localCheckHelp = `usage: ward check [--dir PATH] [--only NAME]

Runs the checks of .ward/checks.json from the working tree, one after another, and prints a summary.
A check with inputs runs in a new directory that holds only a copy of its inputs, untracked files included.
The run is local and not authoritative. It never contacts a ward server and posts no result.
A result that counts for a land is keyed by (repo, tree, check hash, env) and only a runner with a check token posts it.
A pass here does not count for a land.
Exit 0: every check passed. Exit 1: a check failed. Exit 2: usage error or an unreadable check file.`

type localResult struct {
	name string
	took time.Duration
	err  error
}

// runLocalCheck is `ward check [--dir PATH] [--only NAME]`. It returns the exit code.
func runLocalCheck(ctx context.Context, args []string, now func() time.Time, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dir := fs.String("dir", ".", "directory that holds .ward/checks.json")
	only := fs.String("only", "", "run only the check with this name")
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(stdout, localCheckHelp)
		return 0
	} else if err != nil || fs.NArg() != 0 {
		fmt.Fprintln(stderr, localCheckHelp)
		return 2
	}
	data, err := os.ReadFile(filepath.Join(*dir, check.FilePath))
	if err != nil {
		fmt.Fprintln(stderr, "ward check:", err)
		return 2
	}
	file, err := check.ParseFile(data)
	if err != nil {
		fmt.Fprintln(stderr, "ward check:", err)
		return 2
	}
	checks := file.Checks
	if *only != "" {
		i := slices.IndexFunc(checks, func(c check.Required) bool { return c.Name == *only })
		if i < 0 {
			fmt.Fprintf(stderr, "ward check: no check named %q\n", *only)
			return 2
		}
		checks = checks[i : i+1]
	}
	var results []localResult
	for _, c := range checks {
		fmt.Fprintf(stdout, "== %s\n", c.Name)
		start := now()
		err := runLocalIn(ctx, *dir, c, stdout, stderr)
		results = append(results, localResult{c.Name, now().Sub(start), err})
	}
	failed := 0
	fmt.Fprintln(stdout, "== summary")
	for _, r := range results {
		if r.err != nil {
			failed++
			fmt.Fprintf(stdout, "fail  %s  %s  %v\n", r.name, r.took.Round(time.Millisecond), r.err)
			continue
		}
		fmt.Fprintf(stdout, "pass  %s  %s\n", r.name, r.took.Round(time.Millisecond))
	}
	fmt.Fprintln(stdout, "local run: nothing was posted to a ward server, and this does not count for a land")
	if failed > 0 {
		return 1
	}
	return 0
}

// A check with inputs runs on a copy, so an author sees a missing input before a land.
func runLocalIn(ctx context.Context, dir string, c check.Required, stdout, stderr io.Writer) error {
	if len(c.Inputs) == 0 {
		return runLocalOne(ctx, dir, c.Check, stdout, stderr)
	}
	tmp, err := os.MkdirTemp("", "ward-check-")
	if err != nil {
		return err
	}
	defer func() {
		if err := os.RemoveAll(tmp); err != nil {
			fmt.Fprintln(stderr, "ward check:", err)
		}
	}()
	if err := copyView(dir, tmp, c.Inputs); err != nil {
		return err
	}
	return runLocalOne(ctx, tmp, c.Check, stdout, stderr)
}

// copyView makes no empty directory, because a git tree has none.
func copyView(from, to string, inputs []string) error {
	from, err := filepath.EvalSymlinks(from)
	if err != nil {
		return err
	}
	return filepath.WalkDir(from, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == from {
			return err
		}
		rel, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		inside, above := check.MatchInputs(inputs, filepath.ToSlash(rel))
		if d.IsDir() && !inside && !above {
			return fs.SkipDir
		}
		link := d.Type() == fs.ModeSymlink
		if !inside || !link && !d.Type().IsRegular() {
			return nil
		}
		dst := filepath.Join(to, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if link {
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(target, dst)
		}
		return copyFile(path, dst)
	})
}

func copyFile(from, to string) error {
	r, err := os.Open(from)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	info, err := r.Stat()
	if err != nil {
		return err
	}
	w, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(w, r); err != nil {
		_ = w.Close()
		return err
	}
	return w.Close()
}

func runLocalOne(ctx context.Context, dir string, c check.Check, stdout, stderr io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(c.TimeoutSeconds)*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.Run[0], c.Run[1:]...)
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	err := cmd.Run()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("timed out after %ds", c.TimeoutSeconds)
	}
	return err
}
