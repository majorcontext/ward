package manual

import (
	"context"
	"sync"
	"time"

	"github.com/majorcontext/ward/internal/workflow"
)

type Config struct {
	Step    workflow.Step
	Pending workflow.Pending
	Start   time.Time
}

type entry struct {
	dirty    bool
	running  bool
	at       time.Time
	failures int
}

type Driver struct {
	cfg Config

	mu   sync.Mutex
	ctx  context.Context
	now  time.Time
	keys map[workflow.Key]*entry
	wg   sync.WaitGroup
}

var _ workflow.Handle = (*Driver)(nil)

func New(cfg Config) *Driver {
	return &Driver{cfg: cfg, now: cfg.Start, keys: map[workflow.Key]*entry{}}
}

func (d *Driver) Now() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.now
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
	e, ok := d.keys[key]
	if !ok {
		e = &entry{}
		d.keys[key] = e
	}
	e.dirty = true
	return nil
}

func (d *Driver) Wait() { d.wg.Wait() }

func (d *Driver) Advance(by time.Duration) {
	d.mu.Lock()
	d.now = d.now.Add(by)
	d.mu.Unlock()
	d.Settle()
}

func (d *Driver) Settle() {
	for {
		key, ok := d.due()
		if !ok {
			return
		}
		next, err := d.cfg.Step(d.ctx, key)
		d.mu.Lock()
		e := d.keys[key]
		e.at = time.Time{}
		e.running = false
		switch {
		case d.ctx.Err() != nil:
			delete(d.keys, key)
		case err != nil:
			e.failures++
			e.at = d.now.Add(workflow.Retry(e.failures))
		default:
			e.failures = 0
			e.at = next.At
		}
		if e.at.IsZero() && !e.dirty {
			delete(d.keys, key)
		}
		d.mu.Unlock()
		d.wg.Done()
	}
}

func (d *Driver) due() (workflow.Key, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ctx == nil || d.ctx.Err() != nil {
		return "", false
	}
	for k, e := range d.keys {
		if !e.running && (e.dirty || (!e.at.IsZero() && !e.at.After(d.now))) {
			e.dirty = false
			e.running = true
			d.wg.Add(1)
			return k, true
		}
	}
	return "", false
}
