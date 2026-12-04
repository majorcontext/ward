package mirror

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/majorcontext/ward/internal/workflow"
)

const (
	serviceKey workflow.Key = "mirror-service"
	waitGuard               = time.Minute
)

func repoKey(repo string) workflow.Key { return workflow.Key("mirror:" + repo) }

func (e *Engine) repos() []string {
	var out []string
	for _, en := range e.cfg.Mirrors {
		if !slices.Contains(out, en.Repo) {
			out = append(out, en.Repo)
		}
	}
	return out
}

func (e *Engine) pending(context.Context) ([]workflow.Key, error) {
	keys := []workflow.Key{serviceKey}
	for _, repo := range e.repos() {
		keys = append(keys, repoKey(repo))
	}
	return keys, nil
}

func (e *Engine) signal(ctx context.Context, key workflow.Key) {
	if err := e.driver.Signal(ctx, key); err != nil && !errors.Is(err, workflow.ErrNotStarted) && !errors.Is(err, workflow.ErrStopped) {
		e.log.Error("signal a workflow", "key", string(key), "error", err.Error())
	}
}

func (e *Engine) signalAll() {
	for _, repo := range e.repos() {
		e.signal(context.Background(), repoKey(repo))
	}
}

func (e *Engine) signalMirrors(names []string) {
	for _, n := range names {
		if en, ok := e.entries[n]; ok {
			e.signal(context.Background(), repoKey(en.Repo))
		}
	}
}

func (e *Engine) step(ctx context.Context, key workflow.Key) (workflow.Next, error) {
	if key == serviceKey {
		return e.serviceStep(ctx)
	}
	return e.repoStep(ctx, strings.TrimPrefix(string(key), "mirror:"))
}

func next(did bool, now, at time.Time) workflow.Next {
	switch {
	case did:
		return workflow.Next{At: now}
	case at.IsZero():
		return workflow.Next{At: now.Add(waitGuard)}
	}
	return workflow.Next{At: at}
}

func earliest(a, b time.Time) time.Time {
	if a.IsZero() || (!b.IsZero() && b.Before(a)) {
		return b
	}
	return a
}

func wantsOf(ws []Want, scope string) map[string]Want {
	out := map[string]Want{}
	for _, w := range ws {
		if w.Scope == scope {
			out[w.Kind] = w
		}
	}
	return out
}

func (e *Engine) defer_(ctx context.Context, w Want) time.Time {
	at := e.clock.Now().Add(backoff(w.Attempts + 1))
	if err := e.store.DeferWant(ctx, w.Scope, w.Kind, w.Version, w.Attempts+1, at); err != nil && ctx.Err() == nil {
		e.log.Error("store a retry", "scope", w.Scope, "kind", w.Kind, "error", sanitize(err))
	}
	return at
}

func (e *Engine) serviceStep(ctx context.Context) (workflow.Next, error) {
	now := e.clock.Now()
	ws, err := e.store.Wants(ctx)
	if err != nil {
		return workflow.Next{}, err
	}
	svc := wantsOf(ws, ServiceScope)
	var at time.Time
	did := false
	for _, kind := range []string{WantInit, WantReset, WantCatchUp} {
		w, ok := svc[kind]
		if !ok {
			continue
		}
		if w.NextAt.After(now) {
			at = earliest(at, w.NextAt)
		} else if err := e.runService(ctx, w); err != nil {
			if ctx.Err() != nil {
				return workflow.Next{}, nil
			}
			e.log.Warn("control step failed", "kind", kind, "attempt", w.Attempts+1, "error", sanitize(err))
			at = earliest(at, e.defer_(ctx, w))
		} else {
			did = true
			continue
		}
		if kind == WantInit {
			break
		}
	}
	return next(did, now, at), nil
}

func (e *Engine) runService(ctx context.Context, w Want) error {
	switch w.Kind {
	case WantInit:
		return e.initialize(ctx, w)
	case WantReset:
		return e.reset(ctx, w.Version)
	}
	return e.catchUp(ctx, w.Version)
}

func (e *Engine) initialize(ctx context.Context, w Want) error {
	if err := e.ensureSubscription(ctx); err != nil {
		return err
	}
	if err := e.store.RequestWant(ctx, ServiceScope, WantBoot, "", 0); err != nil {
		return err
	}
	if err := e.store.RequestWant(ctx, ServiceScope, WantCatchUp, "", 0); err != nil {
		return err
	}
	if err := e.store.ClearWant(ctx, ServiceScope, WantInit, w.Version); err != nil {
		return err
	}
	e.signalAll()
	e.signal(ctx, serviceKey)
	e.notify("init", "")
	return nil
}

func (e *Engine) seedWanted(ctx context.Context, en Entry, known bool) (bool, error) {
	if !en.Seed {
		return false, nil
	}
	state, err := e.store.Seed(ctx, en.Name)
	return state != seedDone && (state == seedStarted || !known), err
}

func (e *Engine) repoStep(ctx context.Context, repo string) (workflow.Next, error) {
	now := e.clock.Now()
	ws, err := e.store.Wants(ctx)
	if err != nil {
		return workflow.Next{}, err
	}
	if _, initializing := wantsOf(ws, ServiceScope)[WantInit]; initializing {
		return next(false, now, time.Time{}), nil
	}
	svc, err := e.store.Service(ctx)
	if err != nil {
		return workflow.Next{}, err
	}
	boot := wantsOf(ws, ServiceScope)[WantBoot].Version
	var at time.Time
	did := false
	for _, en := range e.cfg.Mirrors {
		if en.Repo != repo {
			continue
		}
		mine := wantsOf(ws, en.Name)
		worked, wait, err := e.mirrorStep(ctx, en, mine, svc.ResetEpoch, boot, now)
		if err != nil {
			return workflow.Next{}, err
		}
		did = did || worked
		at = earliest(at, wait)
	}
	if pw, ok := wantsOf(ws, e.firstMirror(repo))[WantPrune]; ok && !did && at.IsZero() {
		e.wipeClone(repo)
		if err := e.store.ClearWant(ctx, pw.Scope, WantPrune, pw.Version); err != nil {
			return workflow.Next{}, err
		}
	}
	return next(did, now, at), nil
}

func (e *Engine) mirrorStep(ctx context.Context, en Entry, mine map[string]Want, epoch, boot int64, now time.Time) (worked bool, at time.Time, err error) {
	known, err := e.store.HasMirror(ctx, en.Name)
	if err != nil {
		return false, at, err
	}
	if w, ok := mine[WantCleanup]; ok && w.NextAt.After(now) {
		return false, w.NextAt, nil
	}
	if err := e.cleanSeed(ctx, en); err != nil {
		if ctx.Err() != nil {
			return false, at, nil
		}
		e.log.Warn("seed cleanup failed", "mirror", en.Name, "error", sanitize(err))
		w := mine[WantCleanup]
		w.Scope, w.Kind = en.Name, WantCleanup
		return false, e.defer_(ctx, w), nil
	}
	if w, ok := mine[WantCleanup]; ok {
		if err := e.store.ClearWant(ctx, en.Name, WantCleanup, w.Version); err != nil {
			return false, at, err
		}
	}
	if r, ok := mine[WantSeedRefused]; ok && r.Tag != boot {
		if err := e.store.ClearWant(ctx, en.Name, WantSeedRefused, r.Version); err != nil {
			return false, at, err
		}
		delete(mine, WantSeedRefused)
	}
	seeding, err := e.seedWanted(ctx, en, known)
	if err != nil {
		return false, at, err
	}
	if seeding {
		if _, refused := mine[WantSeedRefused]; refused {
			return false, at, nil
		}
		if w, ok := mine[WantSeed]; ok && w.NextAt.After(now) {
			return false, w.NextAt, nil
		}
		if !e.seeded(ctx, en, mine[WantSeed], boot, &at) {
			return false, at, nil
		}
		worked = true
		known = true
		ws, err := e.store.Wants(ctx)
		if err != nil {
			return worked, at, err
		}
		mine = wantsOf(ws, en.Name)
	}
	mirrorEpoch, err := e.store.MirrorEpoch(ctx, en.Name)
	if err != nil {
		return worked, at, err
	}
	rw, requested := mine[WantReconcile]
	if requested || !known || mirrorEpoch < epoch {
		if rw.NextAt.After(now) {
			at = earliest(at, rw.NextAt)
		} else {
			rw.Scope, rw.Kind = en.Name, WantReconcile
			if err := e.reconcile(ctx, en, rw.Version, epoch); err != nil {
				if ctx.Err() != nil {
					return worked, at, nil
				}
				e.log.Warn("reconcile failed", "mirror", en.Name, "error", sanitize(err))
				at = earliest(at, e.defer_(ctx, rw))
			} else {
				worked = true
			}
		}
	}
	due, next, err := e.store.Due(ctx, en.Name, now)
	if err != nil {
		return worked, at, err
	}
	due = e.dropExcluded(ctx, en, due)
	if len(due) > 0 {
		e.batch(ctx, en, due)
		worked = true
	}
	return worked, earliest(at, next), nil
}

func (e *Engine) seeded(ctx context.Context, en Entry, w Want, boot int64, at *time.Time) bool {
	err := e.seed(ctx, en)
	switch {
	case err == nil:
		return true
	case errors.Is(err, errSeedRefused):
		e.log.Warn("seed refused", "mirror", en.Name, "error", err.Error())
		if err := e.store.RequestWant(ctx, en.Name, WantSeedRefused, err.Error(), boot); err != nil && ctx.Err() == nil {
			e.log.Error("store a refused seed", "mirror", en.Name, "error", sanitize(err))
		}
		e.m.seeds.WithLabelValues(en.Name, "refused").Inc()
		e.notify("seed_refused", en.Name)
	case ctx.Err() == nil:
		e.log.Warn("seed failed", "mirror", en.Name, "attempt", w.Attempts+1, "error", sanitize(err))
		w.Scope, w.Kind = en.Name, WantSeed
		*at = earliest(*at, e.defer_(ctx, w))
	}
	return false
}

func (e *Engine) Run(ctx context.Context) error {
	if err := e.store.RequestWant(ctx, ServiceScope, WantInit, "", 0); err != nil {
		return err
	}
	if err := e.driver.Start(ctx); err != nil {
		return err
	}
	<-ctx.Done()
	e.driver.Wait()
	return nil
}

func (e *Engine) RequestReset(ctx context.Context) error {
	if err := e.store.RequestWant(ctx, ServiceScope, WantReset, "", 0); err != nil {
		return err
	}
	e.signal(ctx, serviceKey)
	return nil
}

func (e *Engine) RequestReconcile(ctx context.Context, name string) (bool, error) {
	en, ok := e.entries[name]
	if !ok {
		return false, nil
	}
	if err := e.store.RequestWant(ctx, name, WantReconcile, "", 0); err != nil {
		return true, err
	}
	e.signal(ctx, repoKey(en.Repo))
	return true, nil
}

func (e *Engine) SeedState(ctx context.Context, name string) (state, message string, err error) {
	en, ok := e.entries[name]
	if !ok {
		return "", "", nil
	}
	ws, err := e.store.Wants(ctx)
	if err != nil {
		return "", "", err
	}
	if w, refused := wantsOf(ws, name)[WantSeedRefused]; refused {
		return StateSeedRefused, w.Message, nil
	}
	known, err := e.store.HasMirror(ctx, name)
	if err != nil {
		return "", "", err
	}
	if wanted, err := e.seedWanted(ctx, en, known); err != nil || !wanted {
		return "", "", err
	}
	return StateSeeding, "", nil
}
