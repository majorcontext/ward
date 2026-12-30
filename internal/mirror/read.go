package mirror

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"

	"go.majorcontext.com/motte/api"
	"go.majorcontext.com/motte/client"
	"go.majorcontext.com/motte/grant"

	"go.majorcontext.com/ward/internal/workflow"
)

const (
	readEvery  = 10 * time.Second
	readBudget = 10 * time.Second
	// readBackoffCap is short, so a recovery of motte shows in the age of the reads soon.
	readBackoffCap = time.Minute
	// retryAfterCap bounds a Retry-After, so one wrong header cannot stop the reads for hours.
	retryAfterCap = 5 * time.Minute
)

type readState struct {
	next     time.Time
	failures int
	// head is the time of the last read that reached the newest event.
	head time.Time
}

type reads struct {
	start time.Time
	mu    sync.Mutex
	of    map[string]readState
}

func (r *reads) get(repo string) readState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.of[repo]
}

func (r *reads) set(repo string, s readState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.of[repo] = s
}

// oldest is the earliest time at which ward knew every event of one of the repositories. A repository that no read has
// brought to the newest event counts from the start of the process.
func (r *reads) oldest(repos []string) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out time.Time
	for _, repo := range repos {
		at := r.of[repo].head
		if at.IsZero() {
			at = r.start
		}
		out = earliest(out, at)
	}
	return out
}

// around is d with up to 20 percent more or less.
func around(d time.Duration) time.Duration {
	return time.Duration((0.8 + 0.4*rand.Float64()) * float64(d))
}

func (e *Engine) readStep(ctx context.Context, repo string) (workflow.Next, error) {
	now := e.clock.Now()
	ws, err := e.store.Wants(ctx)
	if err != nil {
		return workflow.Next{}, err
	}
	if _, initializing := wantsOf(ws, ServiceScope)[WantInit]; initializing {
		return next(false, now, time.Time{}), nil
	}
	st := e.reads.get(repo)
	if st.next.IsZero() {
		st.next = now.Add(time.Duration(rand.Float64() * float64(readEvery)))
		e.reads.set(repo, st)
	}
	if st.next.After(now) {
		return workflow.Next{At: st.next}, nil
	}
	after, err := e.readEvents(ctx, repo)
	if ctx.Err() != nil {
		return workflow.Next{}, nil
	}
	now = e.clock.Now()
	if err != nil {
		st.failures++
		st.next = now.Add(max(backoffUpTo(st.failures, readBackoffCap), after))
		e.log.Warn("read of the events failed", "repo", repo, "attempt", st.failures, "error", Sanitize(err))
	} else {
		st = readState{head: now, next: now.Add(around(readEvery))}
	}
	e.reads.set(repo, st)
	if err == nil {
		e.notify("read", "")
	}
	return workflow.Next{At: st.next}, nil
}

// readEvents reads the events of a repository until motte returns the cursor that it got. An empty page is not the end:
// for a read grant, motte examines a limited number of events of all repositories in one answer. With an error it returns the
// time that motte asks ward to wait.
func (e *Engine) readEvents(ctx context.Context, repo string) (after time.Duration, err error) {
	c := e.motte.eventReader(repo, &after, e.clock.Now)
	cursor, err := e.store.ReadCursor(ctx, repo)
	if err != nil {
		return after, err
	}
	fresh := false
	for {
		if cursor == "" {
			// The cursor comes before the reconcile: an event between the two is read again, and the other order would lose it.
			if _, cursor, err = c.Events(ctx, client.FromLatest, 0); err != nil {
				return after, err
			}
			if err := e.store.StartRead(ctx, repo, cursor, e.mirrorNames(repo), e.clock.Now()); err != nil {
				return after, err
			}
			fresh = true
			e.signal(ctx, repoKey(repo))
		}
		evs, to, err := c.Events(ctx, cursor, catchUpPage)
		if !fresh && (errors.Is(err, client.ErrEventsPruned) || errors.Is(err, client.ErrInvalidBody)) {
			e.log.Warn("read cursor refused, taking a new one", "repo", repo)
			cursor = ""
			continue
		}
		if err != nil {
			return after, err
		}
		if err := e.triggerAll(ctx, evs); err != nil {
			return after, err
		}
		if to == cursor {
			return 0, nil
		}
		moved, err := e.store.RecordRead(ctx, repo, cursor, to)
		if err != nil {
			return after, err
		}
		if cursor = to; !moved {
			if cursor, err = e.store.ReadCursor(ctx, repo); err != nil {
				return after, err
			}
			fresh = false
		}
	}
}

// triggerAll stores the triggers of the events, one transaction for each mirror.
func (e *Engine) triggerAll(ctx context.Context, evs []api.Event) error {
	byMirror := map[string][]api.Event{}
	var names []string
	for _, ev := range evs {
		for _, m := range e.mirrorsOf(ev) {
			if byMirror[m] == nil {
				names = append(names, m)
			}
			byMirror[m] = append(byMirror[m], ev)
		}
	}
	defer e.signalMirrors(names)
	for _, m := range names {
		if err := e.store.Triggers(ctx, m, byMirror[m], e.clock.Now()); err != nil {
			return err
		}
	}
	return nil
}

// resetReads makes every repository take a new cursor and reconcile at its next read.
func (e *Engine) resetReads(ctx context.Context, version int64) error {
	if err := e.store.ResetReads(ctx, version); err != nil {
		return err
	}
	e.log.Info("reset done")
	e.notify("reset", "")
	return nil
}

func (m motteSigner) eventReader(repo string, after *time.Duration, now func() time.Time) *client.Client {
	return client.New(m.cfg.URL, m.source(grant.ScopeRead, repo), client.WithBudget(readBudget),
		client.WithHTTPClient(&http.Client{Transport: retryAfterNote{after, now}}))
}

// retryAfterNote keeps the Retry-After of a refusal, which the client of motte does not return.
type retryAfterNote struct {
	after *time.Duration
	now   func() time.Time
}

func (n retryAfterNote) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(req)
	*n.after = 0
	if err == nil && resp.StatusCode >= http.StatusBadRequest {
		*n.after = retryAfter(resp.Header, n.now())
	}
	return resp, err
}

func retryAfter(h http.Header, now time.Time) time.Duration {
	v := h.Get("Retry-After")
	var delay time.Duration
	for _, digit := range v {
		if digit < '0' || digit > '9' {
			if at, err := http.ParseTime(v); err == nil {
				return min(max(at.Sub(now), 0), retryAfterCap)
			}
			return 0
		}
		delay = min(retryAfterCap, delay*10+time.Duration(digit-'0')*time.Second)
	}
	return delay
}
