package land_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/majorcontext/motte/signing"

	"github.com/majorcontext/ward/internal/check"
	"github.com/majorcontext/ward/internal/land"
	"github.com/majorcontext/ward/internal/state/memory"
	"github.com/majorcontext/ward/internal/workflow/local"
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
		if err := st.InsertLand(t.Context(), l); err != nil {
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
	needsRunner := &land.Trial{Head: "y2", Checks: []check.Check{{Name: "unit", Run: []string{"x"}, TimeoutSeconds: 1}}}
	for _, l := range []land.Land{
		{ID: "a", Repo: "r", Ref: "main", Branch: "a", State: land.Checking, Checks: []land.CheckState{}, Trial: &land.Trial{Head: "y"}},
		{ID: "b", Repo: "r", Ref: "main", Branch: "b", State: land.Checking, Checks: []land.CheckState{}, Trial: needsRunner},
	} {
		if err := st.InsertLand(t.Context(), l); err != nil {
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
