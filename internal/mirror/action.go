package mirror

import (
	"context"
	"errors"
	"github.com/majorcontext/ward/internal/gitremote"
	"github.com/majorcontext/ward/internal/syncer"

	"go.opentelemetry.io/otel"

	"github.com/majorcontext/motte/client"
)

// target is what a worker will make true on the remote for one dirty ref. An empty commit means delete.
type target struct {
	ref    Ref
	git    string
	commit string
}

func (e *Engine) span(ctx context.Context, name string) (context.Context, func()) {
	ctx, s := otel.Tracer("ward").Start(ctx, name)
	return ctx, func() { s.End() }
}

func (e *Engine) batch(ctx context.Context, en Entry, due []Ref) {
	e.attempt(ctx, en, due)
	e.afterBatch(ctx)
	e.notify("batch", en.Name)
}

func (e *Engine) afterBatch(ctx context.Context) {
	state, err := e.syncer.Trim(ctx)
	if err != nil {
		return
	}
	e.m.cloneBytes.Set(float64(state.Bytes))
	if state.OverBudget {
		e.m.overBudget.Set(1)
		e.log.Warn("clone cache is over its disk budget", "bytes", state.Bytes)
	} else {
		e.m.overBudget.Set(0)
	}
}

func (e *Engine) fail(ctx context.Context, en Entry, r Ref, class Class) {
	if ctx.Err() != nil {
		return
	}
	now := e.clock.Now()
	err := e.store.RecordFailure(ctx, en.Name, r.Name, r.Version, class, failureText[class], now.Add(backoff(r.Attempts+1)), now)
	if err != nil {
		e.log.Error("record failure", "mirror", en.Name, "ref", r.Name, "error", Sanitize(err))
	}
	e.m.pushes.WithLabelValues(en.Name, string(class)).Inc()
	e.log.Warn("ref action failed", "mirror", en.Name, "ref", r.Name, "class", class, "attempts", r.Attempts+1)
}

func (e *Engine) succeed(ctx context.Context, en Entry, t *target) {
	if ctx.Err() != nil {
		return
	}
	if err := e.store.RecordPush(ctx, en.Name, t.ref.Name, t.ref.Version, t.commit, e.clock.Now()); err != nil {
		e.log.Error("record push", "mirror", en.Name, "ref", t.ref.Name, "error", Sanitize(err))
		return
	}
	result := "pushed"
	if t.commit == "" {
		result = "deleted"
	}
	e.m.pushes.WithLabelValues(en.Name, result).Inc()
}

// readTargets reads each due ref from motte. A ref that motte lacks is a deletion.
func (e *Engine) readTargets(ctx context.Context, en Entry, due []Ref) []*target {
	reader := e.motte.reader(en.Repo)
	var out []*target
	for _, r := range due {
		g, ok := GitRef(r.Name)
		if !ok {
			_ = e.store.RecordPush(ctx, en.Name, r.Name, r.Version, r.Pushed, e.clock.Now())
			continue
		}
		t := &target{ref: r, git: g}
		ref, err := reader.Ref(ctx, r.Name)
		switch {
		case errors.Is(err, client.ErrNotFound):
		case err != nil:
			e.fail(ctx, en, r, ClassMotte)
			continue
		default:
			t.commit = ref.Commit
		}
		out = append(out, t)
	}
	return out
}

func (e *Engine) failAll(ctx context.Context, en Entry, targets []*target, class Class) {
	for _, t := range targets {
		e.fail(ctx, en, t.ref, class)
	}
}

func specsOf(targets []*target) []gitremote.PushSpec {
	var specs []gitremote.PushSpec
	for _, t := range targets {
		specs = append(specs, gitremote.PushSpec{Ref: t.git, Commit: t.commit, Lease: t.ref.Pushed, LeaseSet: t.ref.PushedSet})
	}
	return specs
}

// attempt does one pass over the due refs.
func (e *Engine) attempt(ctx context.Context, en Entry, due []Ref) {
	if targets := e.readTargets(ctx, en, due); len(targets) > 0 {
		e.run(ctx, en, targets, false)
	}
}

// run pushes the targets. A target whose commit could not be fetched fails by the class of the failure, and the others go.
func (e *Engine) run(ctx context.Context, en Entry, targets []*target, final bool) {
	results, class := e.push(ctx, en, specsOf(targets))
	if class != "" {
		e.failAll(ctx, en, targets, class)
		return
	}
	if stale := e.settle(ctx, en, targets, results, final); len(stale) > 0 {
		e.reconcileStale(ctx, en, stale)
	}
}

func (e *Engine) push(ctx context.Context, en Entry, specs []gitremote.PushSpec) (map[string]syncer.Result, Class) {
	creds, release, err := e.remoteCreds(ctx, en)
	if err != nil {
		return nil, credClass(err)
	}
	defer release()
	pctx, end := e.span(ctx, "ward.mirror.push")
	defer end()
	source := syncer.Source{URL: e.motte.gitURL(en.Repo), Cred: func(context.Context) (gitCreds, error) { return e.motte.gitCreds(en.Repo) }}
	res, err := e.syncer.Push(pctx, syncer.PushRequest{Repo: en.Repo, Source: source, Remote: syncer.Endpoint{URL: en.Remote, Cred: creds}, Specs: specs})
	if err != nil {
		return nil, ErrorClass(err)
	}
	return res, ""
}

func (e *Engine) settle(ctx context.Context, en Entry, targets []*target, results map[string]syncer.Result, final bool) []*target {
	var stale []*target
	for _, t := range targets {
		r, ok := results[t.git]
		switch {
		case ok && r.Err != nil:
			e.fail(ctx, en, t.ref, ErrorClass(r.Err))
		case ok && r.Outcome == gitremote.OK:
			e.succeed(ctx, en, t)
		case ok && r.Outcome == gitremote.Stale && !final:
			e.m.pushes.WithLabelValues(en.Name, "stale").Inc()
			stale = append(stale, t)
		case ok || final:
			e.fail(ctx, en, t.ref, ClassRemoteRejected)
		default:
			e.fail(ctx, en, t.ref, ClassLocal)
		}
	}
	return stale
}

// reconcileStale reads the remote value of each refused ref, records it as pushed, and pushes again at once.
func (e *Engine) reconcileStale(ctx context.Context, en Entry, stale []*target) {
	creds, release, err := e.remoteCreds(ctx, en)
	if err != nil {
		e.failAll(ctx, en, stale, credClass(err))
		return
	}
	tips, err := e.remote.List(ctx, en.Remote, creds)
	release()
	if err != nil {
		e.failAll(ctx, en, stale, classifyRemote(err))
		return
	}
	for _, t := range stale {
		t.ref.Pushed, t.ref.PushedSet = tips[t.git], true
		if err := e.store.SetPushed(ctx, en.Name, t.ref.Name, t.ref.Pushed); err != nil {
			e.log.Error("record remote value", "mirror", en.Name, "ref", t.ref.Name, "error", Sanitize(err))
		}
	}
	e.run(ctx, en, stale, true)
}

func hasResult(results map[string]gitremote.Outcome, ref string) bool {
	_, ok := results[ref]
	return ok
}

// dropExcluded clears the work of refs that no current pattern matches and returns the rest. An excluded ref is never touched on the remote.
func (e *Engine) dropExcluded(ctx context.Context, en Entry, due []Ref) []Ref {
	var keep []Ref
	for _, r := range due {
		if en.Matches(r.Name) {
			keep = append(keep, r)
			continue
		}
		if err := e.store.RecordPush(ctx, en.Name, r.Name, r.Version, r.Pushed, e.clock.Now()); err != nil {
			e.log.Error("clear excluded ref", "mirror", en.Name, "error", Sanitize(err))
		}
	}
	return keep
}
