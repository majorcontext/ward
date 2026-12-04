package land

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/majorcontext/motte/client"

	"github.com/majorcontext/ward/internal/workflow/local"
)

func TestNoAnswerClass(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		err  error
		want bool
	}{
		{"land timeout", client.ErrLandTimeout, true},
		{"deadline", fmt.Errorf("x: %w", context.DeadlineExceeded), true},
		{"eof", io.ErrUnexpectedEOF, true},
		{"dial", &url.Error{Op: "Post", Err: &net.OpError{Op: "dial"}}, true},
		{"url local", &url.Error{Op: "Post", Err: errors.New("unsupported scheme")}, false},
		{"5xx", &client.Error{Status: 502}, true},
		{"4xx", &client.Error{Status: 403}, false},
		{"stale", fmt.Errorf("x: %w", client.ErrLandStale), false},
		{"local", errors.New("disk full"), false},
	} {
		if got := noAnswer(c.err); got != c.want {
			t.Errorf("%s: noAnswer = %v, want %v", c.name, got, c.want)
		}
	}
}

type queueStore struct {
	Store
	nexts atomic.Int64
}

func (q *queueStore) NextLands(_ context.Context, k Key, _ int) ([]Land, error) {
	if k.Repo == "r" {
		q.nexts.Add(1)
	}
	return nil, nil
}

func (q *queueStore) UnfinishedKeys(context.Context) ([]Key, error) {
	return []Key{{"r", "main"}, {"other", "main"}}, nil
}

func TestACheckResultRunsTheQueuesOfItsRepository(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		st := &queueStore{}
		s := New(Config{}, st, nil, nil, nil, local.Factory)
		ctx, cancel := context.WithCancel(t.Context())
		_ = s.Start(ctx)
		synctest.Wait()
		before := st.nexts.Load()
		s.onResult("r")
		synctest.Wait()
		if got := st.nexts.Load(); got != before+1 {
			t.Fatalf("the queue of r ran %d times after a result of r, want 1", got-before)
		}
		cancel()
		s.Wait()
	})
}
