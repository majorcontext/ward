package check

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"go.majorcontext.com/ward/internal/workflow"
	"go.majorcontext.com/ward/runnerproto"
	"go.majorcontext.com/ward/wardapi"
)

const (
	resendMargin = 10 * time.Minute
	guard        = time.Minute
)

var (
	// ErrInvalid means that a posted result breaks a rule of the body.
	ErrInvalid = errors.New("check: invalid result")
	// ErrUnknownRequest means that no request has the posted request_id.
	ErrUnknownRequest = errors.New("check: unknown request")
	// ErrOtherRepo means that the request belongs to another repository.
	ErrOtherRepo = errors.New("check: request of another repository")
	// ErrNotRegistered means that the poster is not a runner that leased the request of a pull repository.
	ErrNotRegistered = errors.New("check: runner not registered for the repository")
)

// State is the state of one check for one tree.
type State = wardapi.CheckStatus

const (
	Pending = wardapi.CheckPending
	Pass    = wardapi.CheckPass
	Fail    = wardapi.CheckFail
	Waived  = wardapi.CheckWaived
	Flaky   = wardapi.CheckFlaky
)

// Verdict is the state of one check, and the result behind it: a pass when the state is Pass or Flaky, the fail when it is Fail.
type Verdict struct {
	State  State
	Result Result
}

// Posted is the body that a runner posts.
type Posted = runnerproto.Result

// Manager keeps the results and sends the check requests. Each repository has one workflow, check:<repo>, that replaces a late request.
type Manager struct {
	store   Store
	runners map[string]Runner
	clock   Clock

	driver workflow.Handle

	mu       sync.Mutex
	onResult func(repo string)
	ctx      context.Context
}

// New returns a manager. A nil clock means the wall clock.
func New(store Store, runners []Runner, clock Clock, log *slog.Logger, drive workflow.Factory) *Manager {
	if clock == nil {
		clock = RealClock()
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	m := &Manager{store: store, runners: map[string]Runner{}, clock: clock}
	for _, r := range runners {
		m.runners[r.Repo] = r
	}
	m.driver = drive(workflow.Bound{Step: m.run, Pending: m.pending, Clock: clock, Log: log})
	return m
}

// Start resumes the workflow of every repository that has an open request. The workflows stop when ctx ends.
func (m *Manager) Start(ctx context.Context) error {
	m.mu.Lock()
	m.ctx = ctx
	m.mu.Unlock()
	return m.driver.Start(ctx)
}

// Wait returns when every workflow has stopped. Call it after the context of Start ends.
func (m *Manager) Wait() { m.driver.Wait() }

func (m *Manager) OnResult(f func(repo string)) {
	m.mu.Lock()
	m.onResult = f
	m.mu.Unlock()
}

func (m *Manager) broadcast(repo string) {
	m.mu.Lock()
	f := m.onResult
	m.mu.Unlock()
	if f != nil {
		f(repo)
	}
}

// Runner returns the runner of a repository.
func (m *Manager) Runner(repo string) (Runner, bool) {
	r, ok := m.runners[repo]
	return r, ok
}

// Mark returns the position after the newest result. A fail counts for a land only when it is after its mark.
func (m *Manager) Mark(ctx context.Context) (int64, error) { return m.store.MaxResultID(ctx) }

func (m *Manager) Runs(ctx context.Context, f RunFilter, before int64, n int) ([]Run, error) {
	return m.store.Runs(ctx, f, before, n, m.clock.Now())
}

// MaxFails is the most fails of one key that open a new request. A land can ask for a check again after each fail, so
// without a limit the author of a change repeats a check whose verdict is not the same each time until it passes once.
const MaxFails = 10

// EgressRefused is the summary of the fail that ward records for an egress check that the runner entry does not allow.
const EgressRefused = "the check needs egress, which the runner entry of the repository does not allow"

// NoVerdict reports whether the summary of a fail says that the check gave no verdict: the runner could not run it, or
// ward refused it. Such a fail ends its land and does not count to MaxFails, so an outage does not use up a key.
func NoVerdict(summary string) bool {
	return strings.HasPrefix(summary, "runner error:") || summary == EgressRefused
}

// Verdict reads the state of check c for tree. A pass is final. A fail counts only when it is after mark, or when it is the
// fail number MaxFails of a key that has no pass.
func (m *Manager) Verdict(ctx context.Context, repo, tree, baseTree, diffID string, c Check, mark int64) (Verdict, error) {
	r, ok := m.runners[repo]
	if !ok {
		return Verdict{}, ErrNoRunner
	}
	keyTree, keyBase := ResultKey(c, tree, baseTree, diffID)
	results, err := m.store.Results(ctx, repo, keyTree, c.Hash(), r.Env, keyBase)
	if err != nil {
		return Verdict{}, err
	}
	var pass, fail bool
	var passed, failed Result
	fails := 0
	for _, res := range results {
		if res.Status == StatusPass {
			pass, passed = true, res
			continue
		}
		fail = true
		counts := !NoVerdict(res.Summary)
		if counts {
			fails++
		}
		if res.ID > mark && failed.ID == 0 || counts && fails == MaxFails {
			failed = res
		}
	}
	switch {
	case pass && fail:
		return Verdict{State: Flaky, Result: passed}, nil
	case pass:
		return Verdict{State: Pass, Result: passed}, nil
	case failed.ID != 0:
		return Verdict{State: Fail, Result: failed}, nil
	}
	return Verdict{State: Pending}, nil
}

// EnsureAfter makes sure that a request for check c of tree is open, and starts its delivery when it opens one. It opens no
// request when the key has a fail after the mark, so a fail that arrives while a land reads its verdicts does not make a
// second request. It returns the ID of the open request, or the empty string when none is open.
func (m *Manager) EnsureAfter(ctx context.Context, mark int64, repo, tree, commit, base, baseTree, diffID string, c Check) (string, error) {
	return m.ensure(ctx, repo, tree, commit, base, baseTree, diffID, c, &mark)
}

func (m *Manager) ensure(ctx context.Context, repo, tree, commit, base, baseTree, diffID string, c Check, failedAfter *int64) (string, error) {
	r, ok := m.runners[repo]
	if !ok {
		return "", ErrNoRunner
	}
	id, err := newID()
	if err != nil {
		return "", err
	}
	keyTree, keyBase := ResultKey(c, tree, baseTree, diffID)
	if keyTree == tree {
		keyTree = ""
	}
	open, created, err := m.store.OpenRequest(ctx, Request{ID: id, Repo: repo, Tree: tree, Commit: commit, Check: c, Hash: c.Hash(), Env: r.Env, Base: base, BaseTree: baseTree, KeyTree: keyTree, KeyBase: keyBase, Open: true, FailedAfter: failedAfter})
	if err != nil {
		return "", err
	}
	if created || open.ID != id {
		return open.ID, m.kick(repo)
	}
	return "", nil
}

// Post records a result that the runner kid posted for a repository. A second result for a request changes nothing
// and returns false. For a
// pull repository, kid must be one of the kids of the repository and must have leased the request.
func (m *Manager) Post(ctx context.Context, repo, kid string, p Posted) (Request, bool, error) {
	if (p.Status != StatusPass && p.Status != StatusFail) || len(p.Summary) > runnerproto.MaxSummary || len(p.LogURL) > runnerproto.MaxLogURL {
		return Request{}, false, ErrInvalid
	}
	req, ok, err := m.store.Request(ctx, p.RequestID)
	switch {
	case err != nil:
		return Request{}, false, err
	case !ok:
		return Request{}, false, ErrUnknownRequest
	case req.Repo != repo:
		return Request{}, false, ErrOtherRepo
	}
	if !slices.Contains(m.runners[repo].Kids, kid) {
		return Request{}, false, ErrNotRegistered
	}
	if leased, err := m.store.Leased(ctx, req.ID, kid); err != nil {
		return Request{}, false, err
	} else if !leased {
		return Request{}, false, ErrNotRegistered
	}
	added, err := m.store.AddResult(ctx, Result{RequestID: req.ID, Repo: req.Repo, Tree: req.Key().Tree, Hash: req.Hash, Env: req.Env, KeyBase: req.KeyBase, Status: p.Status, Summary: p.Summary, LogURL: p.LogURL})
	if err != nil {
		return Request{}, false, err
	}
	if added {
		m.broadcast(req.Repo)
	}
	return req, added, nil
}

func checkKey(repo string) workflow.Key { return workflow.Key("check:" + repo) }

func (m *Manager) kick(repo string) error {
	m.mu.Lock()
	ctx := m.ctx
	m.mu.Unlock()
	return m.driver.Signal(ctx, checkKey(repo))
}

func (m *Manager) pending(ctx context.Context) ([]workflow.Key, error) {
	open, err := m.store.OpenRequests(ctx)
	if err != nil {
		return nil, err
	}
	var keys []workflow.Key
	for _, r := range open {
		if k := checkKey(r.Repo); !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	return keys, nil
}

// run replaces each late request of one repository. Next.At is the earliest time at which an open request is late. A request
// that no runner leased has no time, and a lease is a write of the store that sends no signal, so the run looks again after
// guard while such a request is open.
func (m *Manager) run(ctx context.Context, key workflow.Key) (workflow.Next, error) {
	repo := strings.TrimPrefix(string(key), "check:")
	open, err := m.store.OpenRequests(ctx)
	if err != nil {
		return workflow.Next{}, err
	}
	var at time.Time
	arm := func(t time.Time) {
		if at.IsZero() || t.Before(at) {
			at = t
		}
	}
	for _, req := range open {
		if req.Repo != repo {
			continue
		}
		if req.AcceptedAt.IsZero() {
			arm(m.clock.Now().Add(guard))
			continue
		}
		due := req.AcceptedAt.Add(time.Duration(req.Check.TimeoutSeconds)*time.Second + resendMargin)
		if due.After(m.clock.Now()) {
			arm(due)
			continue
		}
		err := m.resend(ctx, req)
		var leased *LeasedError
		switch {
		case errors.As(err, &leased):
			arm(later(leased.Until, m.clock.Now().Add(time.Second)))
		case err != nil:
			return workflow.Next{}, err
		default:
			arm(m.clock.Now().Add(guard))
		}
	}
	return workflow.Next{At: at}, nil
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func (m *Manager) resend(ctx context.Context, old Request) error {
	id, err := newID()
	if err != nil {
		return err
	}
	next := old
	next.ID, next.AcceptedAt, next.Open = id, time.Time{}, true
	_, err = m.store.Supersede(ctx, old.ID, old.AcceptedAt, next, m.clock.Now())
	return err
}

func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
