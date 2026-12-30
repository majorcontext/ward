package check_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.majorcontext.com/ward/internal/check"
	"go.majorcontext.com/ward/internal/state/memory"
	"go.majorcontext.com/ward/internal/state/sqlite"
	"go.majorcontext.com/ward/internal/workflow/local"
	"go.majorcontext.com/ward/internal/workflow/workflowtest"
)

// stepClock is a clock that a test moves.
type stepClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []stepTimer
	added  chan struct{}
}

type stepTimer struct {
	at time.Time
	ch chan time.Time
}

func (c *stepClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }

func (c *stepClock) After(d time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	c.mu.Lock()
	c.timers = append(c.timers, stepTimer{c.now.Add(d), ch})
	c.mu.Unlock()
	c.added <- struct{}{}
	return ch
}

// waitTimer returns when a timer of d is set.
func (c *stepClock) waitTimer(t *testing.T, d time.Duration) {
	t.Helper()
	for {
		c.mu.Lock()
		for _, tm := range c.timers {
			if tm.at.Equal(c.now.Add(d)) {
				c.mu.Unlock()
				return
			}
		}
		c.mu.Unlock()
		select {
		case <-c.added:
		case <-time.After(20 * time.Second): //lint:allow wallclock a wait on a goroutine that no bubble holds
			t.Fatalf("no timer of %s", d)
		}
	}
}

func (c *stepClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	rest := c.timers[:0]
	for _, tm := range c.timers {
		if c.now.Before(tm.at) {
			rest = append(rest, tm)
		} else {
			tm.ch <- c.now
		}
	}
	c.timers = rest
}

// readFailer makes the next reads of the open requests fail.
type readFailer struct {
	check.Store
	fail atomic.Int32
}

func (f *readFailer) OpenRequests(ctx context.Context) ([]check.Request, error) {
	if f.fail.Add(-1) >= 0 {
		return nil, errors.New("the store is busy")
	}
	return f.Store.OpenRequests(ctx)
}

type racer struct {
	check.Store
	once sync.Once
}

func (r *racer) Supersede(ctx context.Context, old string, seen time.Time, next check.Request, now time.Time) (bool, error) {
	r.once.Do(func() { _, _, _ = r.Store.Lease(ctx, []string{"r"}, "k", "l2", now, now) })
	return r.Store.Supersede(ctx, old, seen, next, now)
}

var unit = check.Check{Name: "unit", Run: []string{"x"}, TimeoutSeconds: 60}

func started(t *testing.T, wrap func(check.Store) check.Store) (*sqlite.Store, *stepClock, context.Context, func()) {
	t.Helper()
	st, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	var store check.Store = st
	if wrap != nil {
		store = wrap(st)
	}
	clk := &stepClock{now: time.Unix(1_000_000, 0), added: make(chan struct{}, 64)}
	m := check.New(store, []check.Runner{{Repo: "r", Kids: []string{"k"}, Env: "e"}}, clk, nil, local.Factory)
	ctx, cancel := context.WithCancel(t.Context())
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	stop := func() { cancel(); m.Wait() }
	t.Cleanup(stop)
	if _, err := m.EnsureAfter(ctx, 0, "r", "tree", "commit", "", "", "", unit); err != nil {
		t.Fatal(err)
	}
	return st, clk, ctx, stop
}

func replacedWithin(t *testing.T, st *sqlite.Store, clk *stepClock, old string) {
	t.Helper()
	for {
		if reqs, _ := st.OpenRequests(t.Context()); len(reqs) == 1 && reqs[0].ID != old {
			return
		}
		select {
		case <-clk.added:
		case <-time.After(20 * time.Second): //lint:allow wallclock a wait on a goroutine that no bubble holds
			t.Fatal("the late request was not replaced")
		}
	}
}

const late = 60*time.Second + 10*time.Minute

func TestLateRequestIsSentAgainAfterAStoreReadFails(t *testing.T) {
	t.Parallel()
	var failer *readFailer
	st, clk, ctx, _ := started(t, func(s check.Store) check.Store { failer = &readFailer{Store: s}; return failer })
	clk.waitTimer(t, time.Minute)
	first, _, _ := st.Lease(ctx, []string{"r"}, "k", "l1", clk.Now(), clk.Now().Add(time.Second))
	clk.advance(time.Minute)
	clk.waitTimer(t, late-time.Minute)
	failer.fail.Store(1)
	clk.advance(late - time.Minute)
	clk.waitTimer(t, time.Second)
	clk.advance(time.Second)
	replacedWithin(t, st, clk, first.ID)
}

func TestPullRequestIsNotReplacedWhileQueuedOrLeased(t *testing.T) {
	t.Parallel()
	st, clk, ctx, _ := started(t, nil)
	open := func() string {
		reqs, _ := st.OpenRequests(ctx)
		if len(reqs) != 1 {
			t.Fatalf("open requests = %v", reqs)
		}
		return reqs[0].ID
	}
	first, limit := open(), late
	clk.waitTimer(t, time.Minute)
	clk.advance(limit)
	clk.waitTimer(t, time.Minute)
	if open() != first {
		t.Fatal("a request that waited in the queue was replaced")
	}
	_, _, _ = st.Lease(ctx, []string{"r"}, "k", "l1", clk.Now(), clk.Now().Add(time.Hour))
	clk.advance(limit)
	clk.waitTimer(t, time.Hour-limit)
	if open() != first {
		t.Fatal("a request that holds a live lease was replaced")
	}
	clk.advance(time.Hour - limit)
	clk.waitTimer(t, time.Minute)
	if open() == first {
		t.Fatal("a request whose lease ended was not replaced")
	}
}

func TestRejectedSupersedeIsRetried(t *testing.T) {
	t.Parallel()
	st, clk, ctx, _ := started(t, func(s check.Store) check.Store { return &racer{Store: s} })
	clk.waitTimer(t, time.Minute)
	old, _, _ := st.Lease(ctx, []string{"r"}, "k", "l1", clk.Now(), clk.Now().Add(time.Second))
	clk.advance(late)
	clk.waitTimer(t, time.Minute)
	clk.advance(late)
	replacedWithin(t, st, clk, old.ID)
}

func TestStartReplacesALateRequestOfAnEarlierProcess(t *testing.T) {
	t.Parallel()
	st, clk, ctx, stop := started(t, nil)
	old, _, _ := st.Lease(ctx, []string{"r"}, "k", "l1", clk.Now(), clk.Now().Add(time.Second))
	stop()
	clk.advance(time.Hour)
	second := check.New(st, []check.Runner{{Repo: "r", Kids: []string{"k"}, Env: "e"}}, clk, nil, local.Factory)
	ctx2, cancel := context.WithCancel(t.Context())
	t.Cleanup(func() { cancel(); second.Wait() })
	_ = second.Start(ctx2)
	replacedWithin(t, st, clk, old.ID)
}

func TestLiveLeaseEndingSoonIsLookedAtNoSoonerThanASecond(t *testing.T) {
	t.Parallel()
	st, clk, ctx, _ := started(t, nil)
	clk.waitTimer(t, time.Minute)
	_, _, _ = st.Lease(ctx, []string{"r"}, "k", "l1", clk.Now(), clk.Now().Add(late+100*time.Millisecond))
	clk.advance(late)
	clk.waitTimer(t, time.Second)
}

func TestRepeatedEnsureSignalsAgainAfterALostSignal(t *testing.T) {
	t.Parallel()
	d := &workflowtest.LostSignal{}
	m := check.New(memory.New(), []check.Runner{{Repo: "r", Env: "e"}}, nil, nil, d.Factory)
	if _, err := m.EnsureAfter(t.Context(), 0, "r", "tree", "commit", "", "", "", unit); err == nil {
		t.Fatal("ensure hid the lost signal")
	}
	if _, err := m.EnsureAfter(t.Context(), 0, "r", "tree", "commit", "", "", "", unit); err != nil || d.Calls != 2 {
		t.Fatalf("repeat: err = %v after %d signals, want nil after 2", err, d.Calls)
	}
}

func TestAKeyWithNoPassAndTheMostFailsIsAFailForEveryLaterLand(t *testing.T) {
	t.Parallel()
	st, c := memory.New(), check.Check{Name: "unit", Run: []string{"x"}}
	m := check.New(st, []check.Runner{{Repo: "r", Env: "e"}}, nil, nil, local.Factory)
	for i, want := range append(slices.Repeat([]check.State{check.Pending}, check.MaxFails), check.Fail, check.Flaky) {
		mark, _ := m.Mark(t.Context())
		if v, err := m.Verdict(t.Context(), "r", "tree", "", "", c, mark); err != nil || v.State != want || want == check.Fail && v.Result.Summary != "exit status 1 after 1s" {
			t.Fatalf("after %d results: verdict %v %q, %v, want %s", i, v.State, v.Result.Summary, err, want)
		}
		status := map[bool]check.Status{true: check.StatusPass, false: check.StatusFail}[i == check.MaxFails]
		for n, summary := range []string{"exit status 1 after 1s", "runner error: fetch tree", check.EgressRefused} {
			if _, err := st.AddResult(t.Context(), check.Result{RequestID: fmt.Sprint("q", i, n), Repo: "r", Tree: "tree", Hash: c.Hash(), Env: "e", Status: status, Summary: summary}); err != nil {
				t.Fatal(err)
			}
		}
	}
}
