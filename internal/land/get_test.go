package land_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/majorcontext/ward/internal/check"
	"github.com/majorcontext/ward/internal/land"
	"github.com/majorcontext/ward/internal/state/memory"
	"github.com/majorcontext/ward/internal/workflow/local"
)

type quietStore struct{ land.Store }

func (quietStore) UnfinishedKeys(context.Context) ([]land.Key, error) { return nil, nil }

func TestGetSeesAStateThatAnotherProcessWrote(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		st, ctx := quietStore{memory.New()}, t.Context()
		l := land.Land{ID: "a", Repo: "r", Ref: "main", State: land.Queued}
		_ = st.InsertLand(ctx, l)
		s := land.New(land.Config{}, st, nil, nil, nil, local.Factory)
		_ = s.Start(ctx)
		got := make(chan land.State, 1)
		go func() {
			l, _, _ := s.Get(ctx, "a", 30*time.Second, land.Queued)
			got <- l.State
		}()
		time.Sleep(10 * time.Second)
		l.State = land.Checking
		_ = st.SaveLands(ctx, l)
		time.Sleep(check.PollEvery)
		synctest.Wait()
		if len(got) != 1 {
			t.Fatal("the read did not see a change that no signal announced")
		}
	})
}
