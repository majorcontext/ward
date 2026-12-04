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

	"github.com/majorcontext/ward/internal/workflow"
	"github.com/majorcontext/ward/internal/workflow/local"
	"github.com/majorcontext/ward/runnerproto"
	"github.com/majorcontext/ward/wardapi"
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
	Flaky   = wardapi.CheckFlaky
)

// Verdict is the state of one check, and the failing result when the state is Fail.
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
	wake    func()
	clock   Clock
	log     *slog.Logger

	driver *local.Driver

	mu       sync.Mutex
	onResult func(repo string)
	ctx      context.Context
}

// New returns a manager. wake tells the polling runners that a request is open; it may be nil. A nil clock means the wall clock.
func New(store Store, runners []Runner, wake func(), clock Clock, log *slog.Logger) *Manager {
	if clock == nil {
		clock = RealClock()
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	m := &Manager{store: store, runners: map[string]Runner{}, wake: wake, clock: clock, log: log}
	for _, r := range runners {
		m.runners[r.Repo] = r
	}
	m.driver = local.New(local.Config{Step: m.run, Pending: m.pending, Clock: clock, Log: log})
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

// Verdict reads the state of check c for tree. A pass is final. A fail counts only when it is after mark.
func (m *Manager) Verdict(ctx context.Context, repo, tree, baseTree string, c Check, mark int64) (Verdict, error) {
	r, ok := m.runners[repo]
	if !ok {
		return Verdict{}, ErrNoRunner
	}
	results, err := m.store.Results(ctx, repo, tree, c.Hash(), r.Env, KeyBase(c, baseTree))
	if err != nil {
		return Verdict{}, err
	}
	var pass, fail bool
	var failed Result
	for _, res := range results {
		if res.Status == StatusPass {
			pass = true
			continue
		}
		fail = true
		if res.ID > mark && failed.ID == 0 {
			failed = res
		}
	}
	switch {
	case pass && fail:
		return Verdict{State: Flaky}, nil
	case pass:
		return Verdict{State: Pass}, nil
	case failed.ID != 0:
		return Verdict{State: Fail, Result: failed}, nil
	}
	return Verdict{State: Pending}, nil
}

// Ensure makes sure that a request for check c of tree is open, and starts its delivery when it opens one.
func (m *Manager) Ensure(ctx context.Context, repo, tree, commit, base, baseTree string, c Check) error {
	return m.ensure(ctx, repo, tree, commit, base, baseTree, c, nil)
}

// EnsureAfter is Ensure for a land with the given mark: it opens no request when the key has a fail after the mark, so a fail
// that arrives while a land reads its verdicts does not make a second request.
func (m *Manager) EnsureAfter(ctx context.Context, mark int64, repo, tree, commit, base, baseTree string, c Check) error {
	return m.ensure(ctx, repo, tree, commit, base, baseTree, c, &mark)
}

func (m *Manager) ensure(ctx context.Context, repo, tree, commit, base, baseTree string, c Check, failedAfter *int64) error {
	r, ok := m.runners[repo]
	if !ok {
		return ErrNoRunner
	}
	id, err := newID()
	if err != nil {
		return err
	}
	_, created, err := m.store.OpenRequest(ctx, Request{ID: id, Repo: repo, Tree: tree, Commit: commit, Check: c, Hash: c.Hash(), Env: r.Env, Base: base, BaseTree: baseTree, KeyBase: KeyBase(c, baseTree), Open: true, FailedAfter: failedAfter})
	if err != nil {
		return err
	}
	if created {
		m.kick(repo)
		if m.wake != nil {
			m.wake()
		}
	}
	return nil
}

// Post records a result that the runner kid posted for a repository. A second result for a request changes nothing. For a
// pull repository, kid must be one of the kids of the repository and must have leased the request.
func (m *Manager) Post(ctx context.Context, repo, kid string, p Posted) error {
	if (p.Status != StatusPass && p.Status != StatusFail) || len(p.Summary) > runnerproto.MaxSummary || len(p.LogURL) > runnerproto.MaxLogURL {
		return ErrInvalid
	}
	req, ok, err := m.store.Request(ctx, p.RequestID)
	switch {
	case err != nil:
		return err
	case !ok:
		return ErrUnknownRequest
	case req.Repo != repo:
		return ErrOtherRepo
	}
	if !slices.Contains(m.runners[repo].Kids, kid) {
		return ErrNotRegistered
	}
	if leased, err := m.store.Leased(ctx, req.ID, kid); err != nil {
		return err
	} else if !leased {
		return ErrNotRegistered
	}
	added, err := m.store.AddResult(ctx, Result{RequestID: req.ID, Repo: req.Repo, Tree: req.Tree, Hash: req.Hash, Env: req.Env, KeyBase: req.KeyBase, Status: p.Status, Summary: p.Summary, LogURL: p.LogURL})
	if err != nil {
		return err
	}
	if added {
		m.broadcast(req.Repo)
	}
	return nil
}

func checkKey(repo string) workflow.Key { return workflow.Key("check:" + repo) }

func (m *Manager) kick(repo string) {
	m.mu.Lock()
	ctx := m.ctx
	m.mu.Unlock()
	_ = m.driver.Signal(ctx, checkKey(repo))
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
		_, replaced, err := m.resend(ctx, req)
		var leased *LeasedError
		switch {
		case errors.As(err, &leased):
			arm(leased.Until)
			if !leased.Until.After(m.clock.Now()) {
				arm(m.clock.Now().Add(time.Second))
			}
		case err != nil:
			return workflow.Next{}, err
		case replaced:
			if m.wake != nil {
				m.wake()
			}
			arm(m.clock.Now().Add(guard))
		}
	}
	return workflow.Next{At: at}, nil
}

func (m *Manager) resend(ctx context.Context, old Request) (Request, bool, error) {
	id, err := newID()
	if err != nil {
		return Request{}, false, err
	}
	next := old
	next.ID, next.AcceptedAt, next.Open = id, time.Time{}, true
	ok, err := m.store.Supersede(ctx, old.ID, next, m.clock.Now())
	return next, ok, err
}

func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
