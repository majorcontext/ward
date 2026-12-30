// Package runner is `ward runner`: a check runner that leases check requests from ward, fetches the exact tree,
// runs the argv of the check in a sandbox and posts the result to ward.
package runner

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"
	"unicode/utf8"

	"go.majorcontext.com/ward/internal/check"
	"go.majorcontext.com/ward/internal/plaintext"
	"go.majorcontext.com/ward/internal/runner/sandbox"
	"go.majorcontext.com/ward/runnerdiff"
	"go.majorcontext.com/ward/runnerproto"
)

const (
	tokenLife   = 10 * time.Minute
	postTries   = 8
	postTimeout = 30 * time.Second
	logTail     = 3500
	// maxOutput bounds what one check can hold in the memory of the runner, whatever ward asks for.
	maxOutput     = 1 << 20
	outputTimeout = 10 * time.Second
	fetchLimit    = 10 * time.Minute
)

// Options are the parts of a Runner. Every field except Clock, Log, HTTP, Short, IdleDir and WorkDir is required.
type Options struct {
	WardURL string
	// Token returns a check token for repo.
	Token func(repo string, exp time.Time) (string, error)
	// Fetch writes the files of req.Tree into dir with the motte read grants of grant. It must not follow a link that the tree
	// holds.
	Fetch   func(ctx context.Context, req runnerproto.Request, grant GrantFunc, dir string) error
	Diff    func(ctx context.Context, req runnerproto.Request, grant GrantFunc, lim runnerdiff.Limits) ([]byte, error)
	Sandbox sandbox.Sandbox
	Egress  *sandbox.Egress
	// Concurrency is the most leases that the runner holds at one time.
	Concurrency int
	WorkDir     string
	IdleDir     string
	// CacheDir is the directory of the caches. Each check gets one of its own, new at the start and removed at the end: code
	// of a branch writes it, so another check must not read it. Empty means no cache.
	CacheDir string
	// CacheFromImage starts each cache as a copy of the one in the image, which no check can write.
	CacheFromImage bool
	// CheckDisk is the most bytes that one check may use in WorkDir and CacheDir together. Zero means DefaultCheckDisk.
	CheckDisk int64
	// Short says what the file system of dir lacks for a check to run, or nothing. Nil means that the runner asks the system
	// for the free space and the free inodes.
	Short func(dir string) string
	// RunnerToken returns a runner token. Pull reports the isolation of Sandbox with it.
	RunnerToken func(exp time.Time) (string, error)
	Clock       check.Clock
	Log         *slog.Logger
	HTTP        *http.Client
}

// Runner leases check requests and runs them.
type Runner struct {
	o    Options
	slot chan struct{}
	disk holders
	ctx  context.Context
	wg   sync.WaitGroup
}

// New returns a runner. The runs stop when ctx ends.
func New(ctx context.Context, o Options) *Runner {
	if o.Clock == nil {
		o.Clock = check.RealClock()
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.HTTP == nil {
		o.HTTP = &http.Client{Timeout: postTimeout}
	}
	if o.Concurrency < 1 {
		o.Concurrency = 1
	}
	if o.Short == nil {
		o.Short = short
	}
	return &Runner{o: o, slot: make(chan struct{}, o.Concurrency), ctx: ctx}
}

// Wait returns when every run has ended. Call it after the context of New ends.
func (r *Runner) Wait() { r.wg.Wait() }

// execute runs req and posts the result. It posts nothing when ctx ends first: ward leases the request again.
func (r *Runner) execute(ctx context.Context, l runnerproto.Lease, grant GrantFunc, left *leftovers) {
	req, out := l.Request, &tail{max: max(logTail, min(l.OutputBytes, maxOutput))}
	res := runnerproto.Result{RequestID: req.RequestID}
	start := r.o.Clock.Now()
	runCtx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	status, headline, err := r.work(runCtx, stop, req, grant, left, out)
	var full diskError
	// With an error, the output can hold a message of the container engine, which can name the image and paths of the host.
	switch {
	case err != nil && ctx.Err() != nil:
		return
	case err != nil && errors.As(context.Cause(runCtx), &full):
		res.Status, res.Summary = runnerproto.Fail, clip(full.Error()+"\n"+out.String())
	case err != nil:
		res.Status, res.Summary = runnerproto.Fail, clip("runner error: "+err.Error())
	default:
		took := r.o.Clock.Now().Sub(start).Round(time.Millisecond)
		res.Status, res.Summary = status, clip(fmt.Sprintf("%s after %s\n%s", headline, took, out))
		res.Output = r.output(l, out)
	}
	left.removal.Go(func() { left.remove(r.o.Log) })
	r.post(req, res)
}

// output returns nil when ward asked for no output, or when the output can hold a credential of the runner.
func (r *Runner) output(l runnerproto.Lease, out *tail) *runnerproto.Output {
	if l.OutputBytes <= 0 {
		return nil
	}
	if l.Request.Check.Egress && r.o.Egress != nil && hasCredential(r.o.Egress.Proxy) {
		r.o.Log.Warn("output not sent: the check can print the credential in WARD_RUNNER_EGRESS_PROXY", "request_id", l.Request.RequestID)
		return nil
	}
	text, omittedBytes, omittedLines := out.end(min(l.OutputBytes, maxOutput))
	return &runnerproto.Output{Text: text, OmittedBytes: omittedBytes, OmittedLines: omittedLines}
}

func hasCredential(proxy string) bool {
	u, err := url.Parse(proxy)
	return err != nil || u.User != nil
}

func (r *Runner) work(ctx context.Context, stop context.CancelCauseFunc, req runnerproto.Request, grant GrantFunc, left *leftovers, out *tail) (status runnerproto.Status, headline string, err error) {
	dir, err := left.makeDir(r.o.WorkDir)
	if err != nil {
		return "", "", err
	}
	cache := ""
	if r.o.CacheDir != "" {
		if cache, err = left.makeDir(r.o.CacheDir); err != nil {
			return "", "", err
		}
	}
	watched := make(chan struct{})
	watchCtx, unwatch := context.WithCancel(ctx)
	go func() {
		defer close(watched)
		r.watchDisk(watchCtx, stop, left)
	}()
	defer func() { unwatch(); <-watched }()
	fetchCtx, cancel := context.WithTimeout(ctx, fetchLimit)
	defer cancel()
	if err := r.o.Fetch(fetchCtx, req, grant, dir); err != nil {
		return "", "", fmt.Errorf("fetch tree: %w", err)
	}
	if cache != "" && r.o.CacheFromImage {
		if err := r.o.Sandbox.FillCache(fetchCtx, cache); err != nil {
			return "", "", fmt.Errorf("copy the cache of the image: %w", err)
		}
	}
	spec := sandbox.Spec{Dir: dir, Cache: cache, Argv: req.Check.Run, Timeout: time.Duration(req.Check.TimeoutSeconds) * time.Second, Output: out}
	if req.Check.Egress {
		if r.o.Egress == nil {
			return "", "", errors.New("the check needs egress, and the runner has no WARD_RUNNER_EGRESS_NETWORK")
		}
		spec.Egress = r.o.Egress
	} else {
		spec.Env = append(spec.Env, sandbox.EgressEnv(sandbox.Egress{}, "")...)
	}
	if spec.Diff, err = r.diff(fetchCtx, req, grant, dir); err != nil {
		spec.Env = append(spec.Env, "WARD_DIFF_FILE=", "WARD_DIFF_ERROR="+err.Error())
	} else {
		defer func() {
			if err := os.Remove(spec.Diff); err != nil {
				r.o.Log.Error("diff not removed", "path", spec.Diff, "error", err.Error())
			}
		}()
	}
	o, err := r.o.Sandbox.Run(ctx, spec)
	switch {
	case err != nil:
		return "", "", err
	case o.TimedOut:
		return runnerproto.Fail, fmt.Sprintf("timed out (%ds)", req.Check.TimeoutSeconds), nil
	case o.ExitCode != 0:
		return runnerproto.Fail, fmt.Sprintf("exit code %d", o.ExitCode), nil
	}
	return runnerproto.Pass, "exit code 0", nil
}

func (r *Runner) diff(ctx context.Context, req runnerproto.Request, grant GrantFunc, checkout string) (string, error) {
	if r.o.Diff == nil {
		return "", errors.New("the runner gives no diff")
	}
	d, err := r.o.Diff(ctx, req, grant, runnerdiff.Default)
	if errors.Is(err, runnerdiff.ErrTooLarge) || errors.Is(err, runnerdiff.ErrNoBase) {
		return "", errors.New(runnerdiff.ErrorText(err))
	}
	if err != nil {
		return "", r.diffFailed(req, err)
	}
	path := checkout + ".diff"
	err = os.WriteFile(path, d, 0o644)
	if err == nil {
		err = os.Chmod(path, 0o644)
	}
	if err != nil {
		if rm := os.Remove(path); rm != nil && !errors.Is(rm, fs.ErrNotExist) {
			r.o.Log.Error("diff not removed", "path", path, "error", rm.Error())
		}
		return "", r.diffFailed(req, err)
	}
	return path, nil
}

// diffFailed keeps the cause out of the check, whose output can be public: the cause can name an address or a path of the runner.
func (r *Runner) diffFailed(req runnerproto.Request, err error) error {
	r.o.Log.Warn("diff failed", "request_id", req.RequestID, "error", err.Error())
	return errors.New("diff failed: see the log of the runner")
}

func (r *Runner) post(req runnerproto.Request, res runnerproto.Result) {
	if res.Output != nil {
		// One try and a short time, because the land waits for the result.
		ctx, cancel := context.WithTimeout(r.ctx, outputTimeout)
		err := r.postOnce(ctx, req, res)
		cancel()
		if err == nil {
			return
		}
		r.o.Log.Warn("result not posted with its output", "request_id", req.RequestID, "error", err.Error())
		res.Output = nil
	}
	for attempt := 1; attempt <= postTries; attempt++ {
		err := r.postOnce(r.ctx, req, res)
		var se *runnerproto.StatusError
		if err == nil {
			return
		}
		if errors.As(err, &se) && se.Final() {
			r.o.Log.Error("result refused", "request_id", req.RequestID, "status", se.Code)
			return
		}
		r.o.Log.Warn("result not posted", "request_id", req.RequestID, "attempt", attempt, "error", err.Error())
		select {
		case <-r.o.Clock.After(min(time.Second<<attempt, time.Minute)):
		case <-r.ctx.Done():
			return
		}
	}
}

func (r *Runner) postOnce(ctx context.Context, req runnerproto.Request, res runnerproto.Result) error {
	tok, err := r.o.Token(req.Repo, r.o.Clock.Now().Add(tokenLife))
	if err != nil {
		return err
	}
	return runnerproto.PostResult(ctx, r.o.HTTP, r.o.WardURL, tok, res)
}

func clip(s string) string {
	s = plaintext.Clean(s)
	if len(s) <= runnerproto.MaxSummary {
		return s
	}
	s = s[:runnerproto.MaxSummary]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}
