package land_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.majorcontext.com/motte/api"
	"go.majorcontext.com/motte/meta"
	"go.majorcontext.com/motte/signing"

	"go.majorcontext.com/ward/internal/check"
	"go.majorcontext.com/ward/internal/land"
	"go.majorcontext.com/ward/internal/state/memory"
	"go.majorcontext.com/ward/internal/workflow/local"
)

func TestAFailedStoredCallSetsTheCheckingLandsAfterItBackToTheQueue(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no", http.StatusBadRequest) }))
	t.Cleanup(srv.Close)
	key, err := signing.Generate()
	if err != nil {
		t.Fatal(err)
	}
	st := memory.New()
	for _, l := range []land.Land{
		{ID: "a", Repo: "r", Ref: "main", Branch: "a", State: land.Landing, Checks: []land.CheckState{}, Call: &land.Call{Base: "x", Head: "y", Tree: "z"}},
		{ID: "b", Repo: "r", Ref: "main", Branch: "b", State: land.Checking, Checks: []land.CheckState{}, Trial: &land.Trial{Head: "y2"}},
	} {
		if err := st.InsertLand(t.Context(), l, 1); err != nil {
			t.Fatal(err)
		}
	}
	s := land.New(land.Config{URL: srv.URL, Kid: "k", Key: key}, st, nil, nil, nil, local.Factory)
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	b, _, err := s.Get(t.Context(), "b", 5*time.Second, land.Checking)
	if err != nil || b.State == land.Checking || b.Trial != nil {
		t.Fatalf("b = %+v, %v: when a land fails, the lands after it must leave checking with no stored trial", b, err)
	}
}

func TestAFailedLandOfAResumedPrefixSetsTheLandsAfterItBackToTheQueue(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no", http.StatusBadRequest) }))
	t.Cleanup(srv.Close)
	key, err := signing.Generate()
	if err != nil {
		t.Fatal(err)
	}
	st := memory.New()
	needsRunner := &land.Trial{Head: "y2", Checks: []check.Required{{Check: check.Check{Name: "unit", Run: []string{"x"}, TimeoutSeconds: 1}}}}
	for _, l := range []land.Land{
		{ID: "a", Repo: "r", Ref: "main", Branch: "a", State: land.Checking, Checks: []land.CheckState{}, Trial: &land.Trial{Head: "y"}},
		{ID: "b", Repo: "r", Ref: "main", Branch: "b", State: land.Checking, Checks: []land.CheckState{}, Trial: needsRunner},
	} {
		if err := st.InsertLand(t.Context(), l, 1); err != nil {
			t.Fatal(err)
		}
	}
	s := land.New(land.Config{URL: srv.URL, Kid: "k", Key: key}, st, check.New(st, nil, nil, nil, local.Factory), nil, nil, local.Factory)
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	b, _, err := s.Get(t.Context(), "b", 5*time.Second, land.Checking)
	if err != nil || b.State == land.Checking || b.Trial != nil {
		t.Fatalf("b = %+v, %v: when a land of a resumed prefix fails, every land after it must leave checking with no stored trial", b, err)
	}
}

func TestACanceledLandSetsOnlyTheCheckingLandsAfterItBackToTheQueue(t *testing.T) {
	t.Parallel()
	entered, release := make(chan struct{}, 9), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	key, err := signing.Generate()
	if err != nil {
		t.Fatal(err)
	}
	st := memory.New()
	for _, id := range []string{"a", "b", "c", "d"} {
		if err := st.InsertLand(t.Context(), land.Land{ID: id, Repo: "r", Ref: "main", Branch: id, State: land.Checking, Checks: []land.CheckState{}, Trial: &land.Trial{Head: "y"}}, 1); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"b", "d"} {
		if _, _, err := st.CancelLand(t.Context(), id, meta.Actor{}); err != nil {
			t.Fatal(err)
		}
	}
	s := land.New(land.Config{URL: srv.URL, Kid: "k", Key: key}, st, check.New(st, nil, nil, nil, local.Factory), nil, nil, local.Factory)
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	<-entered
	for id, want := range map[string]land.State{"a": land.Checking, "b": land.Failed, "c": land.Queued, "d": land.Failed} {
		if l, _, err := st.Land(t.Context(), id); err != nil || l.State != want || (l.Trial == nil) != (want == land.Queued) {
			t.Errorf("%s = %+v, %v, want %s", id, l, err, want)
		}
	}
}

// lateCancel cancels a land in the moment in which the worker would begin its final call.
type lateCancel struct{ *memory.Store }

func (s lateCancel) SaveLands(ctx context.Context, ls ...land.Land) error {
	if ls[0].State == land.Landing {
		if _, _, err := s.CancelLand(ctx, ls[0].ID, meta.Actor{}); err != nil {
			return err
		}
	}
	return s.Store.SaveLands(ctx, ls...)
}

func TestACancelBeforeTheFinalCallEndsTheLandWithNoCallAndNoError(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			calls.Add(1)
		}
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(api.ErrorBody{Error: api.Error{Code: api.CodePathNotFound}})
	}))
	t.Cleanup(srv.Close)
	key, err := signing.Generate()
	if err != nil {
		t.Fatal(err)
	}
	st := lateCancel{memory.New()}
	if err := st.InsertLand(t.Context(), land.Land{ID: "a", Repo: "r", Ref: "main", Branch: "a", State: land.Checking, Checks: []land.CheckState{}, Trial: &land.Trial{Head: "y", Tip: "z"}}, 1); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	s := land.New(land.Config{URL: srv.URL, Kid: "k", Key: key}, st, check.New(st, nil, nil, nil, local.Factory), nil, slog.New(slog.NewTextHandler(&log, nil)), local.Factory)
	ctx, stop := context.WithCancel(t.Context())
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	a, _, err := s.Get(ctx, "a", 5*time.Second, land.Checking)
	stop()
	s.Wait()
	if err != nil || a.State != land.Failed || a.Error.Code != land.CodeCanceled || calls.Load() != 0 || log.Len() != 0 {
		t.Fatalf("a = %+v, %v, %d calls, log %q", a, err, calls.Load(), log.String())
	}
}

type failingHistory struct {
	*memory.Store
	calls atomic.Int32
}

func (f *failingHistory) LastEndedLand(ctx context.Context, key land.Key, branch string) (land.Land, time.Time, bool, error) {
	if f.calls.Add(1) == 1 {
		return land.Land{}, time.Time{}, false, errors.New("store down")
	}
	return f.Store.LastEndedLand(ctx, key, branch)
}

func TestAFailedReadOfTheLandsOfAMissingBranchLeavesTheLandToARetry(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/vcs/refs/main":
			_ = json.NewEncoder(w).Encode(api.Ref{Name: "main", Commit: strings.Repeat("a", 40), Generation: 1})
		case strings.HasPrefix(r.URL.Path, "/v1/vcs/refs/"):
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(api.ErrorBody{Error: api.Error{Code: api.CodeNotFound}})
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(api.ErrorBody{Error: api.Error{Code: api.CodePathNotFound}})
		}
	}))
	t.Cleanup(srv.Close)
	key, err := signing.Generate()
	if err != nil {
		t.Fatal(err)
	}
	st := &failingHistory{Store: memory.New()}
	if err := st.InsertLand(t.Context(), land.Land{ID: "a", Repo: "r", Ref: "main", Branch: "gone", State: land.Queued, Checks: []land.CheckState{}}, 1); err != nil {
		t.Fatal(err)
	}
	s := land.New(land.Config{URL: srv.URL, Kid: "k", Key: key}, st, nil, nil, nil, local.Factory)
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	a, _, err := s.Get(t.Context(), "a", 5*time.Second, land.Queued)
	if err != nil || a.State != land.Failed || st.calls.Load() != 2 {
		t.Fatalf("a = %+v after %d reads, %v: a failed read must leave the land to the next step", a, st.calls.Load(), err)
	}
}
