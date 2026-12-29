// Package sandboxtest is the conformance suite of sandbox.Sandbox.
package sandboxtest

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.majorcontext.com/ward/internal/runner/sandbox"
	"go.majorcontext.com/ward/runnerproto"
)

// Impl describes the implementation under test. Commands use only sh, cat, sleep and test. The image of New holds the tree
// of ImageCache at sandbox.CacheMount.
type Impl struct {
	New func(t *testing.T) sandbox.Sandbox
	// Isolated is true when the implementation hides the host file system outside Dir from the check.
	Isolated bool
	// Isolation is the level that the implementation must report.
	Isolation     runnerproto.Isolation
	EgressNetwork string
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	hit chan struct{}
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, err := b.buf.Write(p)
	if b.hit != nil && strings.Contains(b.buf.String(), "started") {
		close(b.hit)
		b.hit = nil
	}
	return n, err
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// ImageCache returns a directory with a cache as an image holds it: another user wrote it, and parts of it are read-only.
func ImageCache(t *testing.T) string {
	t.Helper()
	top := t.TempDir()
	dir := filepath.Join(top, "a", "b")
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	err := errors.Join(os.MkdirAll(dir, 0o700), os.WriteFile(filepath.Join(dir, "f"), []byte("from the image\n"), 0o400),
		os.WriteFile(filepath.Join(top, "a", "tool"), []byte("#!/bin/sh\n"), 0o500), os.Chmod(dir, 0o500))
	if err != nil {
		t.Fatal(err)
	}
	return top
}

// Image makes an image from base that holds ImageCache, and removes it after the test.
func Image(t *testing.T, engine, base string) string {
	t.Helper()
	name := "ward-cache-test-" + strings.ToLower(rand.Text())
	do := func(args ...string) {
		t.Helper()
		if out, err := exec.Command(engine, args...).CombinedOutput(); err != nil {
			t.Fatalf("%s %v: %v\n%s", engine, args, err, out)
		}
	}
	do("create", "--name", name, base, "true")
	t.Cleanup(func() { do("rm", "--force", name) })
	do("cp", ImageCache(t)+"/.", name+":"+sandbox.CacheMount)
	do("commit", name, name)
	t.Cleanup(func() { do("rmi", "--force", name) })
	return name
}

func tree(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "marker"), []byte("tree-content"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func run(t *testing.T, s sandbox.Sandbox, dir string, timeout time.Duration, argv ...string) (sandbox.Outcome, string) {
	t.Helper()
	return runCached(t, s, dir, "", timeout, argv...)
}

func runCached(t *testing.T, s sandbox.Sandbox, dir, cache string, timeout time.Duration, argv ...string) (sandbox.Outcome, string) {
	t.Helper()
	var out syncBuffer
	o, err := s.Run(context.Background(), sandbox.Spec{Dir: dir, Cache: cache, Argv: argv, Timeout: timeout, Output: &out})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return o, out.String()
}

// Run runs the suite against the implementation that impl.New returns.
func Run(t *testing.T, impl Impl) {
	t.Helper()
	const long = time.Minute
	t.Run("isolation", func(t *testing.T) {
		if got := impl.New(t).Isolation(); got != impl.Isolation {
			t.Errorf("Isolation() = %q, want %q", got, impl.Isolation)
		}
		if impl.Isolated && impl.Isolation.Rank() == 0 {
			t.Errorf("an isolated implementation reports %q, which no repository accepts", impl.Isolation)
		}
	})
	t.Run("exit code", func(t *testing.T) {
		s := impl.New(t)
		for _, code := range []string{"0", "3"} {
			o, _ := run(t, s, tree(t), long, "sh", "-c", "exit "+code)
			if want := map[string]int{"0": 0, "3": 3}[code]; o.ExitCode != want || o.TimedOut {
				t.Errorf("exit %s: got %+v", code, o)
			}
		}
	})
	t.Run("missing command", func(t *testing.T) {
		if o, _ := run(t, impl.New(t), tree(t), long, "no-such-command-ward"); o.ExitCode != 127 {
			t.Errorf("got %+v, want exit code 127", o)
		}
	})
	t.Run("a check that ends as a missing command does", func(t *testing.T) {
		s := impl.New(t)
		for _, code := range []int{126, 127} {
			if o, out := run(t, s, tree(t), long, "sh", "-c", fmt.Sprintf("echo ran; exit %d", code)); o.ExitCode != code || out != "ran\n" {
				t.Errorf("exit %d: got %+v and output %q", code, o, out)
			}
		}
	})
	t.Run("working directory and output", func(t *testing.T) {
		o, out := run(t, impl.New(t), tree(t), long, "sh", "-c", "cat marker; echo err >&2")
		if o.ExitCode != 0 || !strings.Contains(out, "tree-content") || !strings.Contains(out, "err") {
			t.Errorf("got %+v and output %q", o, out)
		}
	})
	t.Run("writes reach the tree", func(t *testing.T) {
		dir := tree(t)
		if o, _ := run(t, impl.New(t), dir, long, "sh", "-c", "echo built > artifact"); o.ExitCode != 0 {
			t.Fatalf("got %+v", o)
		}
		if got, err := os.ReadFile(filepath.Join(dir, "artifact")); err != nil || strings.TrimSpace(string(got)) != "built" {
			t.Errorf("artifact: %q, %v", got, err)
		}
	})
	t.Run("each cache is a copy of the one in the image", func(t *testing.T) {
		s := impl.New(t)
		for range 2 {
			dir := t.TempDir()
			if err := errors.Join(os.Chmod(dir, 0o777), s.FillCache(t.Context(), dir)); err != nil {
				t.Fatal(err)
			}
			o, out := runCached(t, s, tree(t), dir, long, "sh", "-c", `cd "$WARD_CACHE_DIR/a/b" && "$WARD_CACHE_DIR/a/tool" && test ! -x f && cat f && echo changed > f && echo new > g`)
			if o.ExitCode != 0 || strings.TrimSpace(out) != "from the image" {
				t.Errorf("got %+v and output %q", o, out)
			}
		}
	})
	t.Run("cache persists for one directory only", func(t *testing.T) {
		s, a, b := impl.New(t), tree(t), tree(t)
		if o, _ := runCached(t, s, tree(t), a, long, "sh", "-c", `test "$GOCACHE" = "$WARD_CACHE_DIR/go-build" && echo kept > "$WARD_CACHE_DIR/f"`); o.ExitCode != 0 {
			t.Fatalf("write: %+v", o)
		}
		if o, out := runCached(t, s, tree(t), a, long, "sh", "-c", `cat "$WARD_CACHE_DIR/f"`); o.ExitCode != 0 || !strings.Contains(out, "kept") {
			t.Errorf("same cache: %+v %q", o, out)
		}
		if o, _ := runCached(t, s, tree(t), b, long, "sh", "-c", `test ! -e "$WARD_CACHE_DIR/f"`); o.ExitCode != 0 {
			t.Errorf("another cache saw the file: %+v", o)
		}
	})
	t.Run("the diff and the variables reach the argv", func(t *testing.T) {
		diff := filepath.Join(t.TempDir(), "diff.patch")
		if err := os.WriteFile(diff, []byte("diff-content\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var out syncBuffer
		o, err := impl.New(t).Run(context.Background(), sandbox.Spec{Dir: tree(t), Argv: []string{"sh", "-c", `cat "$WARD_DIFF_FILE"; echo "$EXTRA"`}, Timeout: long, Output: &out, Diff: diff, Env: []string{"EXTRA=extra-value"}})
		if err != nil || o.ExitCode != 0 || !strings.Contains(out.String(), "diff-content") || !strings.Contains(out.String(), "extra-value") {
			t.Errorf("got %+v, %v and output %q", o, err, out.String())
		}
	})
	t.Run("an egress run sees the proxy and the bundle", func(t *testing.T) {
		ca := filepath.Join(t.TempDir(), "ca.pem")
		if err := os.WriteFile(ca, []byte("bundle\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var out syncBuffer
		e := &sandbox.Egress{Network: "none", Proxy: "http://proxy.invalid:3128", CAFile: ca}
		o, err := impl.New(t).Run(context.Background(), sandbox.Spec{Dir: tree(t), Argv: []string{"/bin/sh", "-c", `echo "$HTTPS_PROXY $HTTP_PROXY $https_proxy $http_proxy"; cat "$SSL_CERT_FILE" "$NODE_EXTRA_CA_CERTS"`}, Timeout: long, Output: &out, Egress: e})
		if p := "http://proxy.invalid:3128"; err != nil || o.ExitCode != 0 || !strings.Contains(out.String(), strings.Repeat(p+" ", 3)+p) || strings.Count(out.String(), "bundle") != 2 {
			t.Errorf("got %+v, %v and output %q", o, err, out.String())
		}
	})
	t.Run("timeout kills the group", func(t *testing.T) {
		done := make(chan sandbox.Outcome, 1)
		go func() {
			o, _ := run(t, impl.New(t), tree(t), time.Second, "sh", "-c", "sleep 300 & sleep 300")
			done <- o
		}()
		select {
		case o := <-done:
			if !o.TimedOut {
				t.Errorf("got %+v, want TimedOut", o)
			}
		case <-time.After(60 * time.Second): //lint:allow wallclock a stuck sandbox is the failure under test
			t.Fatal("Run did not return after the timeout")
		}
	})
	t.Run("cancel ends the run", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		out := &syncBuffer{hit: make(chan struct{})}
		hit := out.hit
		errc := make(chan error, 1)
		go func() {
			_, err := impl.New(t).Run(ctx, sandbox.Spec{Dir: tree(t), Argv: []string{"sh", "-c", "echo started; sleep 300"}, Timeout: long, Output: out})
			errc <- err
		}()
		select {
		case <-hit:
		case <-time.After(60 * time.Second): //lint:allow wallclock a sandbox that never starts is the failure under test
			t.Fatal("the command did not start")
		}
		cancel()
		select {
		case err := <-errc:
			if err == nil {
				t.Error("Run returned no error after cancel")
			}
		case <-time.After(60 * time.Second): //lint:allow wallclock a stuck sandbox is the failure under test
			t.Fatal("Run did not return after cancel")
		}
	})
	for _, end := range []string{"timeout", "cancel"} {
		t.Run("no process outlives a run that ends by "+end, func(t *testing.T) {
			dir := tree(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			out := &syncBuffer{hit: make(chan struct{})}
			hit := out.hit
			timeout := long
			if end == "timeout" {
				timeout = 500 * time.Millisecond
			}
			errc := make(chan error, 1)
			go func() {
				_, err := impl.New(t).Run(ctx, sandbox.Spec{Dir: dir, Argv: []string{"sh", "-c", "(while :; do echo alive >> beat; sleep 0.02; done) & echo started; sleep 300"}, Timeout: timeout, Output: out})
				errc <- err
			}()
			if end == "cancel" {
				select {
				case <-hit:
				case <-time.After(60 * time.Second): //lint:allow wallclock a sandbox that never starts is the failure under test
					t.Fatal("the command did not start")
				}
				cancel()
			}
			select {
			case <-errc:
			case <-time.After(60 * time.Second): //lint:allow wallclock a stuck sandbox is the failure under test
				t.Fatal("Run did not return")
			}
			beat := filepath.Join(dir, "beat")
			var before int64
			if st, err := os.Stat(beat); err == nil {
				before = st.Size()
			}
			time.Sleep(500 * time.Millisecond) //lint:allow wallclock a process that outlives the run acts after the run returned
			if st, err := os.Stat(beat); err == nil && st.Size() > before {
				t.Error("a process of the run was still alive after Run returned")
			}
		})
	}
	if impl.Isolated {
		t.Run("host is hidden", func(t *testing.T) {
			outside := filepath.Join(t.TempDir(), "host-secret")
			if err := os.WriteFile(outside, []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
			if o, out := run(t, impl.New(t), tree(t), long, "test", "!", "-e", outside); o.ExitCode != 0 {
				t.Errorf("the check saw a host file: %+v %q", o, out)
			}
		})
		t.Run("only an egress run joins the egress network", func(t *testing.T) {
			if impl.EgressNetwork == "" {
				t.Fatal("an isolated implementation needs EgressNetwork")
			}
			list := `for i in /sys/class/net/*; do test "$i" = /sys/class/net/lo || echo iface; done; echo x > "$SSL_CERT_FILE"`
			ca := filepath.Join(t.TempDir(), "ca.pem")
			if err := os.WriteFile(ca, []byte("bundle\n"), 0o666); err != nil || os.Chmod(ca, 0o666) != nil {
				t.Fatal(err)
			}
			for _, e := range []*sandbox.Egress{nil, {Network: impl.EgressNetwork, Proxy: "http://proxy.invalid:3128", CAFile: ca}} {
				var out syncBuffer
				_, err := impl.New(t).Run(context.Background(), sandbox.Spec{Dir: tree(t), Argv: []string{"sh", "-c", list}, Timeout: long, Output: &out, Egress: e})
				if got, _ := os.ReadFile(ca); err != nil || strings.Contains(out.String(), "iface") != (e != nil) || string(got) != "bundle\n" {
					t.Errorf("egress %v: %v, output %q, bundle %q", e != nil, err, out.String(), got)
				}
			}
		})
		t.Run("the diff is read-only", func(t *testing.T) {
			diff := filepath.Join(t.TempDir(), "diff.patch")
			if err := os.WriteFile(diff, []byte("diff\n"), 0o666); err != nil || os.Chmod(diff, 0o666) != nil {
				t.Fatal(err)
			}
			var out syncBuffer
			o, err := impl.New(t).Run(context.Background(), sandbox.Spec{Dir: tree(t), Argv: []string{"sh", "-c", `echo changed > "$WARD_DIFF_FILE"`}, Timeout: long, Output: &out, Diff: diff})
			if got, _ := os.ReadFile(diff); err != nil || o.ExitCode == 0 || string(got) != "diff\n" {
				t.Errorf("a write to the diff: %+v, %v, file %q", o, err, got)
			}
		})
	}
}

func BridgeNetwork(engine string) string {
	if strings.Contains(filepath.Base(engine), "podman") {
		return "podman"
	}
	return "bridge"
}
