package runner_test

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"go.majorcontext.com/motte/signing"
	"go.majorcontext.com/ward/internal/runner"
	"go.majorcontext.com/ward/internal/runner/sandbox"
	"go.majorcontext.com/ward/internal/runner/sandbox/fake"
	"go.majorcontext.com/ward/internal/token"
	"go.majorcontext.com/ward/runnerdiff"
	"go.majorcontext.com/ward/runnerproto"
)

// tickClock fires every timer when the test sends on tick, except the one of the disk, which fires when it sends on disk.
type tickClock struct{ tick, disk chan time.Time }

func (tickClock) Now() time.Time { return time.Now() }
func (c tickClock) After(d time.Duration) <-chan time.Time {
	if d == runner.DiskEvery {
		return c.disk
	}
	return c.tick
}

// pullWard is a ward that leases one request, answers each later poll when its request ends, and records what it gets.
type pullWard struct {
	polls, renewals chan string
	results         chan token.Claims
	summaries       chan string
	renewStatus     int
	grantLife       time.Duration
	grants          atomic.Int32
	egress          bool
	outputBytes     int
	outputStatus    int
	outputs         chan string
}

func generate(t testing.TB) *signing.Private {
	t.Helper()
	k, err := signing.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func newPullWard(t *testing.T, pub signing.Public, argv ...string) (*pullWard, string) {
	t.Helper()
	w := &pullWard{polls: make(chan string, 8), renewals: make(chan string, 8), results: make(chan token.Claims, 8), summaries: make(chan string, 8), renewStatus: http.StatusOK, outputStatus: http.StatusOK, outputs: make(chan string, 8), grantLife: time.Minute}
	v := token.NewVerifier(token.Key{Kid: "k", Public: pub, Scopes: []token.Scope{token.ScopeRunner, token.ScopeCheck}})
	first := true
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+runnerproto.LeasesPath, func(rw http.ResponseWriter, r *http.Request) {
		c, err := v.Verify(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), time.Now())
		var in runnerproto.LeaseRequest
		if err != nil || c.Scope != token.ScopeRunner || json.NewDecoder(r.Body).Decode(&in) != nil {
			rw.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.polls <- string(in.Isolation)
		if !first {
			<-r.Context().Done()
			return
		}
		first = false
		chk := runnerproto.Check{Name: "unit", Run: argv, TimeoutSeconds: 300, Egress: w.egress}
		_ = json.NewEncoder(rw).Encode(runnerproto.Lease{LeaseID: "l1", TTLSeconds: 3, OutputBytes: w.outputBytes, Request: runnerproto.Request{
			RequestID: "r1", Repo: "native:widgets", Tree: strings.Repeat("a", 40), Commit: strings.Repeat("b", 40), Check: chk, CheckHash: chk.Hash(), Env: "e"}})
	})
	mux.HandleFunc("POST "+runnerproto.RenewPath("l1"), func(rw http.ResponseWriter, _ *http.Request) {
		w.renewals <- "l1"
		rw.WriteHeader(w.renewStatus)
		_, _ = rw.Write([]byte(`{"ttl_seconds":3}`))
	})
	mux.HandleFunc("POST "+runnerproto.GrantPath("l1"), func(rw http.ResponseWriter, r *http.Request) {
		if c, err := v.Verify(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), time.Now()); err != nil || c.Scope != token.ScopeRunner {
			rw.WriteHeader(http.StatusUnauthorized)
			return
		}
		n := w.grants.Add(1)
		_ = json.NewEncoder(rw).Encode(runnerproto.Grant{Grant: fmt.Sprintf("g%d", n), Exp: time.Now().Add(w.grantLife).Unix()})
	})
	mux.HandleFunc("POST "+runnerproto.ResultsPath, func(rw http.ResponseWriter, r *http.Request) {
		c, err := v.Verify(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), time.Now())
		if err != nil {
			rw.WriteHeader(http.StatusUnauthorized)
			return
		}
		var res runnerproto.Result
		_ = json.NewDecoder(r.Body).Decode(&res)
		if o := res.Output; o != nil {
			w.outputs <- fmt.Sprintf("%d %d %s", o.OmittedBytes, o.OmittedLines, o.Text)
			if w.outputStatus != http.StatusOK {
				rw.WriteHeader(w.outputStatus)
				return
			}
		}
		w.summaries <- res.Summary
		w.results <- c
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return w, srv.URL
}

func startPull(t *testing.T, wardURL string, key *signing.Private, clk tickClock, opts ...func(*runner.Options)) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	o := runner.Options{
		WardURL:     wardURL,
		RunnerToken: func(exp time.Time) (string, error) { return runnerproto.MintRunnerToken("k", key, "test", exp) },
		Token: func(repo string, exp time.Time) (string, error) {
			return runnerproto.MintCheckToken("k", key, repo, "test", exp)
		},
		Fetch:       func(context.Context, runnerproto.Request, runner.GrantFunc, string) error { return nil },
		Sandbox:     fake.Sandbox{Level: runnerproto.IsolationGVisor},
		Concurrency: 1,
		WorkDir:     t.TempDir(),
		Clock:       clk,
	}
	for _, f := range opts {
		f(&o)
	}
	r := runner.New(ctx, o)
	done := make(chan struct{})
	go func() { r.Pull(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done; r.Wait() })
}

func TestPullRunsALeasedCheckAndPostsTheResult(t *testing.T) {
	t.Parallel()
	key := generate(t)
	pub := key.Public()
	w, url := newPullWard(t, pub, "sh", "-c", "exit 0")
	startPull(t, url, key, tickClock{tick: make(chan time.Time)})
	if iso := <-w.polls; iso != "gvisor" {
		t.Errorf("the poll reported isolation %q", iso)
	}
	if c := <-w.results; c.Scope != token.ScopeCheck || c.Repo != "native:widgets" || c.Kid != "k" {
		t.Errorf("result token claims = %+v", c)
	}
}

func TestPullGuardsTheLeaseAndStopsAtShutdown(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	key := generate(t)
	w, url := newPullWard(t, key.Public(), "sh", "-c", "exit 0")
	atFetch, resume := make(chan struct{}), make(chan struct{})
	tick := make(chan time.Time)
	startPull(t, url, key, tickClock{tick: tick}, func(o *runner.Options) {
		o.IdleDir = dir
		o.Fetch = func(ctx context.Context, _ runnerproto.Request, _ runner.GrantFunc, _ string) error {
			close(atFetch)
			select {
			case <-resume:
			case <-ctx.Done():
			}
			return ctx.Err()
		}
	})
	<-w.polls
	<-atFetch
	f, err := os.Open(filepath.Join(dir, "leases"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("shutdown during fetch: lock error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "closed"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	close(resume)
	<-w.results
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	select {
	case <-w.polls:
		t.Fatal("polled after shutdown")
	case tick <- time.Now():
	}
	if info, err := f.Stat(); err != nil || info.Size() != 1 {
		t.Fatalf("lease count: %v, %v", info, err)
	}
}

func TestPullGivesTheFetchADeadline(t *testing.T) {
	t.Parallel()
	key := generate(t)
	pub := key.Public()
	w, url := newPullWard(t, pub, "sh", "-c", "exit 0")
	bounded := make(chan bool, 1)
	startPull(t, url, key, tickClock{tick: make(chan time.Time)}, func(o *runner.Options) {
		o.Fetch = func(ctx context.Context, _ runnerproto.Request, _ runner.GrantFunc, _ string) error {
			_, ok := ctx.Deadline()
			bounded <- ok
			return nil
		}
	})
	if !<-bounded {
		t.Error("the context of the fetch has no deadline")
	}
	<-w.results
}

func TestPullStopsACheckWhenTheLeaseIsLost(t *testing.T) {
	t.Parallel()
	key := generate(t)
	pub := key.Public()
	w, url := newPullWard(t, pub, "sh", "-c", "sleep 300")
	w.renewStatus = http.StatusGone
	clk := tickClock{tick: make(chan time.Time)}
	startPull(t, url, key, clk)
	<-w.polls
	clk.tick <- time.Now()
	<-w.renewals
	<-w.polls
	select {
	case c := <-w.results:
		t.Fatalf("a check that lost its lease posted a result: %+v", c)
	default:
	}
}

func TestPullFetchesAGrantForTheLeaseAndDropsItWhenTheLeaseIsLost(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		life time.Duration
		want []string
	}{"a grant is kept until 15 s before it expires": {time.Minute, []string{"g1", "g1"}}, "a grant that expires sooner is fetched again": {10 * time.Second, []string{"g1", "g2"}}} {
		t.Run(name, func(t *testing.T) {
			key := generate(t)
			w, url := newPullWard(t, key.Public(), "sh", "-c", "sleep 300")
			w.renewStatus, w.grantLife = http.StatusGone, c.life
			held := make(chan runner.GrantFunc, 1)
			clk := tickClock{tick: make(chan time.Time)}
			startPull(t, url, key, clk, func(o *runner.Options) {
				o.Fetch = func(ctx context.Context, _ runnerproto.Request, grant runner.GrantFunc, _ string) error {
					for _, want := range c.want {
						if g, err := grant(ctx); err != nil || g != want {
							t.Errorf("grant = %q, %v, want %q", g, err, want)
						}
					}
					held <- grant
					return nil
				}
			})
			grant := <-held
			<-w.polls
			clk.tick <- time.Now()
			<-w.renewals
			<-w.polls
			before := w.grants.Load()
			if g, err := grant(t.Context()); err == nil || w.grants.Load() != before {
				t.Fatalf("grant after the lease was lost = %q, %v, %d fetches: want an error and no fetch", g, err, w.grants.Load()-before)
			}
		})
	}
}

func TestPullGivesTheCheckTheDiffOrTheReasonThatItHasNone(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		diff string
		err  error
		want string
	}{"a diff": {"the-diff", nil, "the-diff"}, "a diff over the limit": {"", runnerdiff.ErrTooLarge, "file=[] error: diff too large"}, "no base": {"", runnerdiff.ErrNoBase, "file=[] error: the request has no base"},
		"another failure": {"", errors.New("dial motte.test"), "file=[] error: diff failed: see the log of the runner\n"}} {
		t.Run(name, func(t *testing.T) {
			key := generate(t)
			w, url := newPullWard(t, key.Public(), "sh", "-c", `cat "$WARD_DIFF_FILE" 2>/dev/null; echo "file=[${WARD_DIFF_FILE-unset}] error: $WARD_DIFF_ERROR"`)
			startPull(t, url, key, tickClock{tick: make(chan time.Time)}, func(o *runner.Options) {
				o.Diff = func(context.Context, runnerproto.Request, runner.GrantFunc, runnerdiff.Limits) ([]byte, error) {
					return []byte(c.diff), c.err
				}
			})
			if got := <-w.summaries; !strings.Contains(got, c.want) {
				t.Fatalf("summary = %q, want %q", got, c.want)
			}
		})
	}
}

func TestPullPostsPlainText(t *testing.T) {
	t.Parallel()
	key := generate(t)
	w, url := newPullWard(t, key.Public(), "sh", "-c", `printf '\033[31mred\033[0m \033]0;title\007\000end\n'`)
	startPull(t, url, key, tickClock{tick: make(chan time.Time)})
	if got := <-w.summaries; !strings.HasSuffix(got, "\nred end\n") {
		t.Fatalf("summary = %q, want plain text", got)
	}
}

func TestPullGivesTheProxyOnlyToACheckThatNeedsEgress(t *testing.T) {
	t.Parallel()
	proxy := &sandbox.Egress{Network: "egress", Proxy: "http://egress-proxy:1"}
	for name, c := range map[string]struct {
		check  bool
		runner *sandbox.Egress
		want   string
	}{"an egress check": {true, proxy, "proxy=egress"}, "another check": {false, proxy, "proxy=empty"}, "an egress check on a runner with no egress": {true, nil, "runner error: the check needs egress"}} {
		t.Run(name, func(t *testing.T) {
			key := generate(t)
			w, url := newPullWard(t, key.Public(), "/bin/sh", "-c", `case "${HTTPS_PROXY-unset}" in http://egress-proxy:1) echo proxy=egress;; "") echo proxy=empty;; *) echo proxy=other;; esac`)
			w.egress = c.check
			startPull(t, url, key, tickClock{tick: make(chan time.Time)}, func(o *runner.Options) { o.Egress = c.runner })
			if got := <-w.summaries; !strings.Contains(got, c.want) {
				t.Fatalf("summary = %q, want %q", got, c.want)
			}
		})
	}
}

func TestPullGivesEachCheckAnEmptyCacheAndRemovesWhatItLeaves(t *testing.T) {
	t.Parallel()
	key, work, cache, outside := generate(t), t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.Chmod(outside, 0o500); err != nil {
		t.Fatal(err)
	}
	const leave = `test -n "$WARD_CACHE_DIR" && test -z "$(ls -A "$WARD_CACHE_DIR")" || exit 1
BAD=$(printf '\377')
for d in "$WARD_CACHE_DIR" "$PWD"; do
	cd "$d" && ln -s "$OUTSIDE" link && mkdir -p m/ro m/none "$BAD" $LONG one/$LONG || exit 2
	touch m/ro/f m/none/f "$BAD/f" one/$LONG/f && chmod 555 m/ro "$BAD" one/$LONG && chmod 0 m/none || exit 3
	mv one/${LONG%%/*} $LONG/ && chmod 555 $LONG ${LONG%%/*} m "$d" || exit 4
done`
	for range 2 {
		w, url := newPullWard(t, key.Public(), "sh", "-c", "OUTSIDE="+outside+" LONG="+strings.Repeat(strings.Repeat("d", 250)+"/", 9)+"d\n"+leave)
		startPull(t, url, key, tickClock{tick: make(chan time.Time)}, func(o *runner.Options) { o.WorkDir, o.CacheDir = work, cache })
		<-w.polls
		if sum := <-w.summaries; !strings.HasPrefix(sum, "exit code 0") {
			t.Fatalf("the check saw another cache: %s", sum)
		}
		<-w.polls
		for _, dir := range []string{work, cache} {
			if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
				t.Fatalf("%s holds %v, %v", dir, left, err)
			}
		}
	}
	if st, err := os.Stat(outside); err != nil || st.Mode().Perm() != 0o500 {
		t.Errorf("the target of a link changed: %v, %v", st, err)
	}
}

func TestPullStartsEachCacheAsTheOneInTheImage(t *testing.T) {
	t.Parallel()
	key, cache, image := generate(t), t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(image, "f"), []byte("image"), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		w, url := newPullWard(t, key.Public(), "sh", "-c", `cd "$WARD_CACHE_DIR" && cat f && echo branch > f && echo branch > g`)
		startPull(t, url, key, tickClock{tick: make(chan time.Time)}, func(o *runner.Options) {
			o.CacheDir, o.CacheFromImage, o.Sandbox = cache, true, fake.Sandbox{Level: runnerproto.IsolationGVisor, ImageCache: image}
		})
		if sum := <-w.summaries; !strings.HasPrefix(sum, "exit code 0") || !strings.HasSuffix(sum, "\nimage") {
			t.Fatalf("the check did not start with the cache of the image: %s", sum)
		}
	}
	if left, err := os.ReadDir(image); err != nil || len(left) != 1 {
		t.Errorf("the image holds %v, %v", left, err)
	}
}

func TestACheckThatUsesTooMuchDiskIsStopped(t *testing.T) {
	t.Parallel()
	blocks := func(name string) string { return "dd if=/dev/zero of=" + name + " bs=1048576 count=3 2>/dev/null; " }
	for name, c := range map[string]struct {
		script string
		want   string
	}{
		"work and cache together": {blocks("a") + "echo wrote; " + blocks("$WARD_CACHE_DIR/b") + "exec sleep 600", "the check used more than 4 MiB in its work and cache directories\nwrote"},
		"levels":                  {"i=0; p=d; while [ $i -lt 300 ]; do p=$p/d; i=$((i+1)); done; mkdir -p $p; echo deep; exec sleep 600", "the work or cache directory of the check has more than 256 levels"},
		"a closed directory":      {"mkdir d; " + blocks("d/a") + "echo wrote; chmod 0300 d .; " + blocks("d/b") + "exec sleep 600", "the check used more than 4 MiB in its work and cache directories\nwrote"},
		"below the limit":         {blocks("a") + "echo wrote; exit 3", "exit code 3"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			key, clk := generate(t), tickClock{tick: make(chan time.Time), disk: make(chan time.Time)}
			w, url := newPullWard(t, key.Public(), "sh", "-c", c.script)
			w.outputBytes = 1 << 20
			startPull(t, url, key, clk, func(o *runner.Options) { o.CacheDir, o.CheckDisk = t.TempDir(), 4<<20 })
			for {
				select {
				case clk.disk <- time.Now():
				case got := <-w.summaries:
					if !strings.HasPrefix(got, c.want) {
						t.Fatalf("summary = %q, want %q", got, c.want)
					}
					if ended := name == "below the limit"; len(w.outputs) == 1 != ended {
						t.Errorf("%d outputs, the check ended by itself: %v", len(w.outputs), ended)
					}
					return
				}
			}
		})
	}
}

func TestANearlyFullDiskStopsTheLargestCheckAndTakesNoLease(t *testing.T) {
	t.Parallel()
	key, clk := generate(t), tickClock{tick: make(chan time.Time), disk: make(chan time.Time)}
	w, url := newPullWard(t, key.Public(), "sh", "-c", "exec sleep 600")
	var state atomic.Int32
	asked := make(chan struct{}, 64)
	startPull(t, url, key, clk, func(o *runner.Options) {
		o.Short = func(string) string {
			select {
			case asked <- struct{}{}:
			default:
			}
			if state.Load() != 1 {
				return "no room"
			}
			return ""
		}
	})
	<-asked
	clk.disk <- time.Now()
	<-asked
	select {
	case <-w.polls:
		t.Fatal("the runner asked for a lease with no room")
	default:
	}
	state.Store(1)
	clk.disk <- time.Now()
	<-w.polls
	state.Store(2)
	for {
		select {
		case clk.disk <- time.Now():
		case got := <-w.summaries:
			if !strings.HasPrefix(got, "runner error: no room") {
				t.Fatalf("summary = %q", got)
			}
			return
		}
	}
}

func TestTheDirectoriesOfACheckGoWhileThePostWaits(t *testing.T) {
	t.Parallel()
	key, work := generate(t), t.TempDir()
	w, url := newPullWard(t, key.Public(), "sh", "-c", "exit 0")
	w.summaries = make(chan string)
	fetched := make(chan struct{})
	startPull(t, url, key, tickClock{tick: make(chan time.Time)}, func(o *runner.Options) {
		o.WorkDir = work
		o.Fetch = func(context.Context, runnerproto.Request, runner.GrantFunc, string) error { close(fetched); return nil }
	})
	<-fetched
	for {
		if left, err := os.ReadDir(work); err != nil {
			t.Fatal(err)
		} else if len(left) == 0 {
			break
		}
		if t.Context().Err() != nil {
			return
		}
		runtime.Gosched()
	}
	<-w.summaries
	<-w.results
}

func TestPullPostsTheEndOfTheOutputThatWardAsksFor(t *testing.T) {
	t.Parallel()
	const lines, all = "printf 'one\\ntwo\\nthree\\n'", "0 0 one\ntwo\nthree\n"
	for name, c := range map[string]struct {
		bytes, status       int
		script, proxy, want string
		sandbox             error
	}{
		"all":                        {bytes: 1 << 20, want: all},
		"the end":                    {bytes: 11, want: "4 1 two\nthree\n"},
		"not asked":                  {},
		"more than the runner keeps": {bytes: 9 << 20, script: "head -c 3145728 /dev/zero | tr '\\0' x; printf END", want: "2097155 0 " + strings.Repeat("x", 1<<20-3) + "END"},
		"refused":                    {bytes: 1 << 20, status: http.StatusBadRequest, want: all},
		"no answer":                  {bytes: 1 << 20, status: http.StatusBadGateway, want: all},
		"proxy":                      {bytes: 1 << 20, proxy: "http://proxy.test:3128", want: all},
		"proxy with a password":      {bytes: 1 << 20, proxy: "http://user:pw@proxy.test:3128"},
		"engine failure":             {bytes: 1 << 20, sandbox: errors.New("no container")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			key := generate(t)
			w, url := newPullWard(t, key.Public(), "sh", "-c", cmp.Or(c.script, lines))
			w.outputBytes, w.outputStatus, w.egress = c.bytes, cmp.Or(c.status, http.StatusOK), c.proxy != ""
			startPull(t, url, key, tickClock{tick: make(chan time.Time)}, func(o *runner.Options) {
				o.Egress = &sandbox.Egress{Network: "n", Proxy: c.proxy}
				if c.sandbox != nil {
					o.Sandbox = brokenSandbox{o.Sandbox, c.sandbox}
				}
				o.HTTP = &http.Client{Transport: shortOutput{t}}
			})
			if got := <-w.summaries; len(got) > runnerproto.MaxSummary || c.script != "" && !strings.HasSuffix(got, "xEND") || c.script == "" && c.sandbox == nil && !strings.HasSuffix(got, "one\ntwo\nthree\n") {
				t.Errorf("summary = %q", got)
			}
			got := ""
			if len(w.outputs) > 0 {
				got = <-w.outputs
			}
			if got != c.want {
				t.Errorf("output = %.80q (%d bytes), want %.80q", got, len(got), c.want)
			}
		})
	}
}

// brokenSandbox fails after the engine wrote its own message to the output.
type brokenSandbox struct {
	sandbox.Sandbox
	err error
}

func (s brokenSandbox) Run(_ context.Context, spec sandbox.Spec) (sandbox.Outcome, error) {
	_, _ = io.WriteString(spec.Output, "docker: no image registry.test/private")
	return sandbox.Outcome{}, s.err
}

// shortOutput fails when a result with an output can hold back the plain result for a long time.
type shortOutput struct{ t *testing.T }

func (s shortOutput) RoundTrip(r *http.Request) (*http.Response, error) {
	if end, ok := r.Context().Deadline(); r.URL.Path == runnerproto.ResultsPath {
		raw, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(raw))
		if has := bytes.Contains(raw, []byte(`"output":`)); has != (ok && time.Until(end) <= 10*time.Second) {
			s.t.Errorf("a result with an output: %v, deadline %v %v", has, end, ok)
		}
	}
	return http.DefaultTransport.RoundTrip(r)
}
