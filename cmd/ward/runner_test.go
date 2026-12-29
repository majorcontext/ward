package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.majorcontext.com/motte/client"

	"go.majorcontext.com/ward/internal/token"
	"go.majorcontext.com/ward/internal/wardtest"
	"go.majorcontext.com/ward/runnerproto"
	"go.majorcontext.com/ward/wardapi"
)

const unitChecks = `{"checks":[{"name":"unit","run":["make","test"],"timeout_seconds":60}]}`

type runnerRequest = runnerproto.Request

// fakeRunner is the runner of a test. It polls ward for a lease, as a pull runner does, only when the test asks. It never
// renews a lease.
type fakeRunner struct {
	t   *testing.T
	h   *harness
	url atomic.Value
}

func newRunner(t *testing.T) *fakeRunner {
	t.Helper()
	return &fakeRunner{t: t}
}

// Attach points the runner at the ward of the harness.
func (r *fakeRunner) Attach(h *wardtest.Harness, url string) {
	r.h = &harness{h}
	r.url.Store(url)
}

func (r *fakeRunner) poll(ctx context.Context) (*runnerproto.Lease, error) {
	tok := r.h.Cached("runner", func() string {
		tok, err := runnerproto.MintRunnerToken(wardtest.RunnerKid, r.h.CallerSK, "fake", time.Now().Add(10*time.Minute))
		if err != nil {
			r.t.Error(err)
		}
		return tok
	})
	return runnerproto.PollLease(ctx, http.DefaultClient, r.url.Load().(string), tok, runnerproto.IsolationGVisor)
}

// next returns the next request that the runner leases.
func (r *fakeRunner) next() runnerRequest {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(r.t.Context(), 20*time.Second) //lint:allow wallclock a wait on a request from another goroutine that no bubble holds
	defer cancel()
	for ctx.Err() == nil {
		if lease, err := r.poll(ctx); err == nil && lease != nil {
			return lease.Request
		}
	}
	r.t.Fatal("the runner got no request")
	return runnerRequest{}
}

// extra returns the requests that the runner can lease now, after a short wait.
func (r *fakeRunner) extra() []runnerRequest {
	r.t.Helper()
	var out []runnerRequest
	for {
		ctx, cancel := context.WithTimeout(r.t.Context(), 300*time.Millisecond) //lint:allow wallclock a wait for a request that no bubble holds
		lease, err := r.poll(ctx)
		cancel()
		if err != nil || lease == nil {
			return out
		}
		out = append(out, lease.Request)
	}
}

func (h *harness) checkToken(repo string) string { return h.Token(token.ScopeCheck, repo) }

func (p *wardProc) result(tok string, body map[string]any) (int, []byte) {
	p.h.T.Helper()
	raw, _ := json.Marshal(body)
	return p.Do("POST", "/v1/results", tok, raw, nil)
}

// answer posts a result for a request with the check token of the repository and expects 200.
func (p *wardProc) answer(req runnerRequest, status, summary string) {
	p.h.T.Helper()
	code, body := p.result(p.h.checkToken(p.h.Repo), map[string]any{"request_id": req.RequestID, "status": status, "summary": summary, "log_url": "https://logs.example/" + req.RequestID})
	if code != http.StatusOK {
		p.h.T.Fatalf("result = %d %s", code, body)
	}
}

type landState struct {
	ID, Repo, Ref, Branch, State, Tree string
	Checks                             []wardapi.LandCheck
	Tip                                string
	Generation                         int64
	FastForward                        bool `json:"fast_forward"`
	Commits                            []struct{ Old, New string }
	BranchDeleted                      bool `json:"branch_deleted"`
	Error                              *struct {
		Code, Message string
		Details       map[string]any
	}
}

func (p *wardProc) landGet(tok, id, query string) (int, landState) {
	p.h.T.Helper()
	code, body := p.Do("GET", "/v1/lands/"+id+query, tok, nil, nil)
	var l landState
	_ = json.Unmarshal(body, &l)
	return code, l
}

// postLand posts a land with the land token of the repository and expects 202.
func (h *harness) postLand(p *wardProc, ref, branch string, extra map[string]any) landState {
	h.T.Helper()
	m := map[string]any{"ref": ref}
	for k, v := range extra {
		m[k] = v
	}
	code, body := p.Do("POST", "/v1/lands", h.landToken(h.Repo), h.landBody(branch, m), nil)
	var l landState
	if code != http.StatusAccepted || json.Unmarshal(body, &l) != nil || l.ID == "" || l.State != "queued" {
		h.T.Fatalf("post land = %d %s", code, body)
	}
	return l
}

// awaitLand reads the land until it is in state want. Each wait names the state that the last read saw.
func (h *harness) awaitLand(p *wardProc, id, want string) landState {
	h.T.Helper()
	for query := ""; ; {
		code, l := p.landGet(h.landToken(h.Repo), id, query)
		switch {
		case code != http.StatusOK:
			h.T.Fatalf("read land = %d", code)
		case l.State == want:
			return l
		case l.State == "failed" || l.State == "landed":
			h.T.Fatalf("land ended in %s (error %+v), want %s", l.State, l.Error, want)
		}
		query = "?wait=30&state=" + l.State
	}
}

// seedChecked puts the check file and a.txt on main in one commit and returns main.
func (h *harness) seedChecked(file string) string {
	h.T.Helper()
	base := h.CommitOn(h.mainTip(), map[string]string{"a.txt": "base\n", ".ward/checks.json": file}, "seed")
	h.Push("main", base, false)
	h.protectMain()
	return base
}

func (h *harness) treeOf(commit string) string {
	h.T.Helper()
	c, err := h.ReadClient().Commit(h.T.Context(), commit)
	if err != nil {
		h.T.Fatal(err)
	}
	return c.Tree
}

func (h *harness) mainFile(name string) string {
	h.T.Helper()
	data, err := h.ReadClient().File(h.T.Context(), h.Repo, h.mainTip(), name)
	if err != nil {
		h.T.Fatal(err)
	}
	return strings.TrimSpace(string(data))
}

func (h *harness) mainLacks(name string) bool {
	h.T.Helper()
	_, err := h.ReadClient().File(h.T.Context(), h.Repo, h.mainTip(), name)
	if err != nil && !errors.Is(err, client.ErrPathNotFound) {
		h.T.Fatal(err)
	}
	return err != nil
}

func (h *harness) mainTip() string {
	h.T.Helper()
	r, err := h.ReadClient().Ref(h.T.Context(), "main")
	if err != nil {
		h.T.Fatal(err)
	}
	return r.Commit
}

// signalWriter collects output and closes seen when it holds the text.
type signalWriter struct {
	mu   sync.Mutex
	sb   strings.Builder
	want string
	seen chan struct{}
	once sync.Once
}

func (w *signalWriter) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.sb.Write(b)
	if strings.Contains(w.sb.String(), w.want) {
		w.once.Do(func() { close(w.seen) })
	}
	return len(b), nil
}

func (w *signalWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sb.String()
}

// newTickClock returns a fake clock and a function that waits until a timer of d is set on it.
func newTickClock(t *testing.T) (*wardtest.FakeClock, func(time.Duration)) {
	ticks := make(chan struct{}, 64)
	clk := wardtest.NewFakeClock(func() {
		select {
		case ticks <- struct{}{}:
		default:
		}
	})
	clk.Ticks = ticks
	return clk, func(d time.Duration) {
		t.Helper()
		for !clk.HasTimer(d) {
			select {
			case <-ticks:
			case <-time.After(20 * time.Second): //lint:allow wallclock a wait on a goroutine that no bubble holds
				t.Fatalf("no timer of %s", d)
			}
		}
	}
}
