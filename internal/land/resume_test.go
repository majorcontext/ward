package land_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.majorcontext.com/motte/api"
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
