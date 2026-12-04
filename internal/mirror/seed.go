package mirror

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/majorcontext/ward/internal/gitremote"
	"github.com/majorcontext/ward/internal/syncer"
	"sort"

	"github.com/majorcontext/motte/api"
	"github.com/majorcontext/motte/client"
	"github.com/majorcontext/motte/grant"
)

const (
	seedStarted = "started"
	seedDone    = "done"

	// StateSeeding and StateSeedRefused are the mirror states that a seed reports.
	StateSeeding     = "seeding"
	StateSeedRefused = "seed_refused"

	// DefaultSeedMaxObjects and DefaultSeedMaxBytes are the size of one seed push. Both are below the limits of a push to motte.
	DefaultSeedMaxObjects = 50000
	DefaultSeedMaxBytes   = 32 << 20
	// DefaultSeedMaxInflated bounds the whole size of the objects of one seed push, as motte bounds its inflated data.
	DefaultSeedMaxInflated = 32 << 20

	emptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
)

var errSeedRefused = errors.New("seed refused")

func refusal(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errSeedRefused, fmt.Sprintf(format, args...))
}

// checkSeedRefs refuses when a ref of motte holds a value that the seed neither wrote nor found at its start.
func checkSeedRefs(motte []api.Ref, expect map[string]SeedRef) error {
	cur := map[string]string{}
	for _, r := range motte {
		cur[r.Name] = r.Commit
		if x, ok := expect[r.Name]; !ok || (r.Commit != x.Commit && r.Commit != x.Next) {
			return refusal("the motte ref %s changed since the seed wrote it", r.Name)
		}
	}
	for name, x := range expect {
		if x.Commit != "" && cur[name] == "" {
			return refusal("the motte ref %s was deleted since the seed wrote it", name)
		}
	}
	return nil
}

// unseeded reports whether the refs are the ones that a new repository of motte has: main at a root commit with an empty tree.
func unseeded(ctx context.Context, r *client.Client, refs []api.Ref) (bool, error) {
	if len(refs) != 1 || refs[0].Name != "main" {
		return false, nil
	}
	obj, err := r.Object(ctx, refs[0].Commit)
	if err != nil {
		return false, err
	}
	if bytes.Contains(obj.Data, []byte("\nparent ")) {
		return false, nil
	}
	c, err := r.Commit(ctx, refs[0].Commit)
	if err != nil {
		return false, err
	}
	return c.Tree == emptyTree, nil
}

// seed copies the matching refs of the remote into the motte repository, once.
func (e *Engine) seed(ctx context.Context, en Entry) (err error) {
	reader := e.motte.reader(en.Repo)
	refs, err := reader.Refs(ctx)
	if err != nil {
		return err
	}
	state, err := e.store.Seed(ctx, en.Name)
	if err != nil {
		return err
	}
	if state != seedStarted {
		ok, err := unseeded(ctx, reader, refs)
		if err != nil {
			return err
		}
		if !ok {
			return refusal("the motte repository already has history")
		}
		if err := e.store.SetSeedRef(ctx, en.Name, "main", SeedRef{Commit: refs[0].Commit}); err != nil {
			return err
		}
		if err := e.store.SetSeed(ctx, en.Name, seedStarted); err != nil {
			return err
		}
	}
	expect, err := e.store.SeedRefs(ctx, en.Name)
	if err != nil {
		return err
	}
	if err := checkSeedRefs(refs, expect); err != nil {
		return err
	}
	sctx, end := e.span(ctx, "ward.mirror.seed")
	err = e.copyRemote(sctx, en, refs)
	end()
	if err != nil {
		e.m.seeds.WithLabelValues(en.Name, "failed").Inc()
		return err
	}
	if err := e.store.FinishSeed(ctx, en.Name); err != nil {
		return err
	}
	e.m.seeds.WithLabelValues(en.Name, "seeded").Inc()
	e.notify("seed", en.Name)
	return nil
}

func (e *Engine) copyRemote(ctx context.Context, en Entry, motteRefs []api.Ref) error {
	creds, release, err := e.remoteCreds(ctx, en)
	if err != nil {
		return err
	}
	current := map[string]string{}
	for _, r := range motteRefs {
		current[r.Name] = r.Commit
	}
	remote := syncer.Endpoint{URL: en.Remote, Cred: creds}
	plan, err := e.syncer.SeedPlan(ctx, syncer.SeedPlanRequest{Repo: en.Repo, Remote: remote, Patterns: en.Refs, TargetRefs: current,
		Limits: syncer.SeedLimits{Objects: e.cfg.SeedMaxObjects, Packed: e.cfg.SeedMaxBytes, Inflated: e.cfg.SeedMaxInflated}})
	release()
	if err != nil {
		return err
	}
	for _, p := range plan {
		if err := e.pushSeed(ctx, en, p); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) pushSeed(ctx context.Context, en Entry, p syncer.SeedPush) error {
	target, err := e.motte.mergeCreds(en.Repo, p.Stored)
	if err != nil {
		return err
	}
	if err := e.store.SetSeedRef(ctx, en.Name, p.Stored, SeedRef{Commit: p.Lease, Next: p.Commit}); err != nil {
		return err
	}
	origin, release, err := e.remoteCreds(ctx, en)
	if err != nil {
		return err
	}
	defer release()
	pctx, end := e.span(ctx, "ward.mirror.seed.push")
	res, err := e.syncer.PushSource(pctx, syncer.PushSourceRequest{Repo: en.Repo, Target: syncer.Endpoint{URL: e.motte.gitURL(en.Repo), Cred: target}, Origin: syncer.Endpoint{URL: en.Remote, Cred: origin},
		Specs: []gitremote.PushSpec{{Ref: p.Git, Commit: p.Commit, Lease: p.Lease, LeaseSet: true}}})
	end()
	if err != nil {
		return err
	}
	if res[p.Git] != gitremote.OK || !hasResult(res, p.Git) {
		return fmt.Errorf("motte refused the push of %s", p.Git)
	}
	return e.store.SetSeedRef(ctx, en.Name, p.Stored, SeedRef{Commit: p.Commit})
}

// cleanSeed deletes from motte the refs that an earlier seed wrote and that are not mirrorable, once. It deletes a ref
// only while motte holds a value that the seed record says ward wrote, and it never touches any other ref.
func (e *Engine) cleanSeed(ctx context.Context, en Entry) error {
	if done, err := e.store.SeedCleaned(ctx, en.Name); done || err != nil {
		return err
	}
	if state, err := e.store.Seed(ctx, en.Name); state == "" || err != nil {
		return err
	}
	expect, err := e.store.SeedRefs(ctx, en.Name)
	if err != nil {
		return err
	}
	var stale []string
	for name := range expect {
		if !Mirrorable(name) {
			stale = append(stale, name)
		}
	}
	sort.Strings(stale)
	if len(stale) > 0 {
		if err := e.deleteSeeded(ctx, en, stale, expect); err != nil {
			return err
		}
	}
	if err := e.store.FinishSeedCleanup(ctx, en.Name, stale); err != nil {
		return err
	}
	e.notify("cleanup", en.Name)
	return nil
}

func (e *Engine) deleteSeeded(ctx context.Context, en Entry, stale []string, expect map[string]SeedRef) error {
	refs, err := e.motte.reader(en.Repo).Refs(ctx)
	if err != nil {
		return err
	}
	current := map[string]string{}
	for _, r := range refs {
		current[r.Name] = r.Commit
	}
	var specs []gitremote.PushSpec
	var named []string
	for _, name := range stale {
		cur, x := current[name], expect[name]
		git, ok := GitRef(name)
		switch {
		case cur == "" || !ok:
		case cur == x.Commit || cur == x.Next:
			specs = append(specs, gitremote.PushSpec{Ref: git, Lease: cur, LeaseSet: true})
			named = append(named, name)
		default:
			e.log.Warn("seed cleanup skipped a ref that motte holds at another value", "mirror", en.Name, "ref", name)
		}
	}
	if len(specs) == 0 {
		return nil
	}
	for from := 0; from < len(specs); from += grant.MaxRefs {
		to := min(from+grant.MaxRefs, len(specs))
		creds, err := e.motte.mergeCreds(en.Repo, named[from:to]...)
		if err != nil {
			return err
		}
		res, err := e.syncer.PushSource(ctx, syncer.PushSourceRequest{Repo: en.Repo, Target: syncer.Endpoint{URL: e.motte.gitURL(en.Repo), Cred: creds}, Specs: specs[from:to]})
		if err != nil {
			return err
		}
		for _, sp := range specs[from:to] {
			if !hasResult(res, sp.Ref) || res[sp.Ref] != gitremote.OK {
				return fmt.Errorf("motte refused the delete of %s", sp.Ref)
			}
		}
	}
	return nil
}
