package prune

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"go.majorcontext.com/ward/internal/workflow"
)

const (
	Every = time.Hour
	Keep  = 30 * 24 * time.Hour
)

const Key workflow.Key = "prune:state"

type Store interface {
	Prune(ctx context.Context, before time.Time) (int64, error)
}

type Config struct {
	Store Store
	// Outputs holds the outputs of checks. It may be nil.
	Outputs Store
	Now     func() time.Time
	Log     *slog.Logger
}

type Workflow struct{ cfg Config }

func New(cfg Config) *Workflow {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	return &Workflow{cfg: cfg}
}

func (w *Workflow) Pending(context.Context) ([]workflow.Key, error) { return []workflow.Key{Key}, nil }

func (w *Workflow) Step(ctx context.Context, _ workflow.Key) (workflow.Next, error) {
	now := w.cfg.Now()
	n, err := w.cfg.Store.Prune(ctx, now.Add(-Keep))
	if n > 0 {
		w.cfg.Log.Info("state pruned", "rows", n)
	}
	if w.cfg.Outputs != nil {
		_, oerr := w.cfg.Outputs.Prune(ctx, now.Add(-Keep))
		err = errors.Join(err, oerr)
	}
	if err != nil {
		return workflow.Next{}, err
	}
	return workflow.Next{At: now.Add(Every)}, nil
}

// Service runs the prune on the wall clock: a timer of the injected clock is a step that a test of the workers counts and advances.
type Service struct{ driver workflow.Handle }

func NewService(cfg Config, drive workflow.Factory) *Service {
	w := New(cfg)
	return &Service{driver: drive(workflow.Bound{Step: w.Step, Pending: w.Pending, Log: w.cfg.Log})}
}

func (s *Service) Start(ctx context.Context) error { return s.driver.Start(ctx) }

func (s *Service) Wait() { s.driver.Wait() }
