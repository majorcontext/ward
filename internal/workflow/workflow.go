package workflow

import (
	"context"
	"errors"
	"log/slog"
	"time"
)

type Key string

type Next struct {
	At time.Time
}

type Step func(ctx context.Context, key Key) (Next, error)

type Pending func(ctx context.Context) ([]Key, error)

type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

type Driver interface {
	Start(ctx context.Context) error
	Signal(ctx context.Context, key Key) error
}

type Bound struct {
	Step    Step
	Pending Pending
	Clock   Clock
	Log     *slog.Logger
}

type Handle interface {
	Driver
	Wait()
}

type Factory func(Bound) Handle

var (
	ErrNotStarted = errors.New("workflow: the driver is not started")
	ErrStopped    = errors.New("workflow: the driver is stopped")
)

const (
	retryBase = time.Second
	retryCap  = time.Minute
)

func Retry(failures int) time.Duration {
	if failures < 1 || failures > 20 {
		return retryCap
	}
	return min(retryBase<<(failures-1), retryCap)
}
