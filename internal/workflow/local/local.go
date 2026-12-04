package local

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/majorcontext/ward/internal/workflow"
)

type Config struct {
	Step    workflow.Step
	Pending workflow.Pending
	Clock   workflow.Clock
	Log     *slog.Logger
}

type Driver struct {
	cfg Config

	mu    sync.Mutex
	ctx   context.Context
	slots map[workflow.Key]chan struct{}
	wg    sync.WaitGroup
}

var _ workflow.Handle = (*Driver)(nil)

func Factory(b workflow.Bound) workflow.Handle {
	return New(Config{Step: b.Step, Pending: b.Pending, Clock: b.Clock, Log: b.Log})
}

func New(cfg Config) *Driver {
	if cfg.Clock == nil {
		cfg.Clock = wall{}
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	return &Driver{cfg: cfg, slots: map[workflow.Key]chan struct{}{}}
}

func (d *Driver) Start(ctx context.Context) error {
	keys, err := d.cfg.Pending(ctx)
	if err != nil {
		return err
	}
	d.mu.Lock()
	d.ctx = ctx
	d.mu.Unlock()
	for _, k := range keys {
		if err := d.Signal(ctx, k); err != nil {
			d.wg.Wait()
			return err
		}
	}
	return nil
}

func (d *Driver) Signal(_ context.Context, key workflow.Key) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ctx == nil {
		return workflow.ErrNotStarted
	}
	if d.ctx.Err() != nil {
		return workflow.ErrStopped
	}
	if wake, ok := d.slots[key]; ok {
		select {
		case wake <- struct{}{}:
		default:
		}
		return nil
	}
	wake := make(chan struct{}, 1)
	d.slots[key] = wake
	d.wg.Add(1)
	go d.run(d.ctx, key, wake)
	return nil
}

func (d *Driver) Wait() { d.wg.Wait() }

func (d *Driver) run(ctx context.Context, key workflow.Key, wake chan struct{}) {
	defer d.wg.Done()
	failures := 0
	for {
		if ctx.Err() != nil {
			d.release(key)
			return
		}
		next, err := d.cfg.Step(ctx, key)
		if ctx.Err() != nil {
			continue
		}
		if err != nil {
			failures++
			d.cfg.Log.Error("run a workflow step", "key", string(key), "error", err.Error())
		} else {
			failures = 0
		}
		d.mu.Lock()
		select {
		case <-wake:
			d.mu.Unlock()
			continue
		default:
		}
		if failures == 0 && next.At.IsZero() {
			delete(d.slots, key)
			d.mu.Unlock()
			return
		}
		d.mu.Unlock()
		delay := workflow.Retry(failures)
		if failures == 0 {
			if delay = next.At.Sub(d.cfg.Clock.Now()); delay <= 0 {
				continue
			}
		}
		select {
		case <-d.cfg.Clock.After(delay):
		case <-wake:
		case <-ctx.Done():
		}
	}
}

func (d *Driver) release(key workflow.Key) {
	d.mu.Lock()
	delete(d.slots, key)
	d.mu.Unlock()
}

type wall struct{}

func (wall) Now() time.Time                         { return time.Now() }
func (wall) After(d time.Duration) <-chan time.Time { return time.After(d) }
