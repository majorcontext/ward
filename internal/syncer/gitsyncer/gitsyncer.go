// Package gitsyncer is the syncer.Syncer that runs the git binary over a cache of bare clones on the local disk.
package gitsyncer

import (
	"context"
	"errors"
	"fmt"
	"github.com/majorcontext/ward/internal/syncer"
	"log/slog"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/majorcontext/ward/internal/gitremote"
	"github.com/majorcontext/ward/internal/gitremote/gitbin"
	"github.com/majorcontext/ward/internal/mirror"
)

const (
	DefaultDiskBudget = 20 << 30
	DefaultIdleTTL    = 168 * time.Hour
	DefaultTimeout    = 10 * time.Minute
	fetchBatch        = 200
	seedFetchSpec     = "+%s:%s"
)

// Config says where the clones live and how the cache is bounded. Repos lists the repositories that have a mirror: Trim deletes
// the clone of any other.
type Config struct {
	DataDir    string
	Askpass    string
	Timeout    time.Duration
	DiskBudget int64
	IdleTTL    time.Duration
	Repos      []string
	Clock      interface{ Now() time.Time }
	Log        *slog.Logger
}

type Syncer struct {
	cfg    Config
	git    *gitRunner
	remote gitremote.Remote
	locks  repoLocks
}

var _ syncer.Syncer = (*Syncer)(nil)

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func New(cfg Config) *Syncer {
	if cfg.Timeout == 0 {
		cfg.Timeout = DefaultTimeout
	}
	if cfg.DiskBudget == 0 {
		cfg.DiskBudget = DefaultDiskBudget
	}
	if cfg.IdleTTL == 0 {
		cfg.IdleTTL = DefaultIdleTTL
	}
	if cfg.Clock == nil {
		cfg.Clock = realClock{}
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	runner := gitbin.Runner{Home: cfg.DataDir, Askpass: cfg.Askpass, Timeout: cfg.Timeout}
	return &Syncer{cfg: cfg, git: &gitRunner{runner}, remote: runner, locks: repoLocks{m: map[string]*sync.Mutex{}}}
}

type repoLocks struct {
	mu sync.Mutex
	m  map[string]*sync.Mutex
}

func (r *repoLocks) get(repo string) *sync.Mutex {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.m[repo] == nil {
		r.m[repo] = &sync.Mutex{}
	}
	return r.m[repo]
}

func (s *Syncer) locked(repo string) func() {
	l := s.locks.get(repo)
	l.Lock()
	return l.Unlock
}

func (s *Syncer) Push(ctx context.Context, req syncer.PushRequest) (map[string]syncer.Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	defer s.locked(req.Repo)()
	res, err := s.pushOnce(ctx, req, false)
	if err != nil && ctx.Err() == nil && mirror.ErrorClass(err) == mirror.ClassLocal {
		s.wipe(req.Repo)
		res, err = s.pushOnce(ctx, req, true)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if res == nil {
		res = map[string]syncer.Result{}
	}
	for _, sp := range req.Specs {
		if _, ok := res[sp.Ref]; !ok {
			if err == nil {
				err = &syncer.LocalError{Err: errors.New("the push reported no result")}
			}
			res[sp.Ref] = syncer.Result{Err: err}
		}
	}
	return res, nil
}

// fetchSource gets the commits that the clone lacks, and returns the failure of each commit that it could not get. A fetch
// failure that is not the network or the source returns as an error, so that Push repeats on a new clone. A credential
// failure never discards the clone. When a fetch of several commits fails, the commits come one by one, so that one commit
// that the source lacks fails only its own specs.
func (s *Syncer) fetchSource(ctx context.Context, req syncer.PushRequest, clone string, need []string, final bool) (map[string]*syncer.SourceError, error) {
	failed := map[string]*syncer.SourceError{}
	cred, err := req.Source.Cred(ctx)
	if err != nil {
		for _, c := range need {
			failed[c] = &syncer.SourceError{Err: err}
		}
		return failed, nil
	}
	err = s.git.fetch(ctx, clone, req.Source.URL, cred, need)
	if err == nil {
		return nil, nil
	}
	each := [][]string{need}
	if len(need) > 1 {
		each = nil
		for _, c := range need {
			each = append(each, []string{c})
		}
	}
	for _, group := range each {
		if len(need) > 1 {
			if err = s.git.fetch(ctx, clone, req.Source.URL, cred, group); err == nil {
				continue
			}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		se := &syncer.SourceError{Err: err, Transport: mirror.TransportFailure(err)}
		if !se.Transport && !final {
			return nil, se
		}
		for _, c := range group {
			failed[c] = se
		}
	}
	return failed, nil
}

func (s *Syncer) pushOnce(ctx context.Context, req syncer.PushRequest, final bool) (map[string]syncer.Result, error) {
	clone, err := s.ensureClone(ctx, req.Repo)
	if err != nil {
		return nil, &syncer.LocalError{Err: err}
	}
	var wanted []string
	for _, sp := range req.Specs {
		if sp.Commit != "" {
			wanted = append(wanted, sp.Commit)
		}
	}
	results := map[string]syncer.Result{}
	specs := req.Specs
	if need := s.missing(ctx, clone, wanted); len(need) > 0 {
		failed, err := s.fetchSource(ctx, req, clone, need, final)
		if err != nil {
			return nil, err
		}
		if len(failed) > 0 {
			specs = nil
			for _, sp := range req.Specs {
				if se, ok := failed[sp.Commit]; ok {
					results[sp.Ref] = syncer.Result{Err: se}
				} else {
					specs = append(specs, sp)
				}
			}
		}
	}
	local := map[string]string{}
	for _, sp := range specs {
		if sp.Commit != "" {
			local[sp.Ref] = sp.Commit
		}
	}
	if len(local) > 0 {
		if err := s.git.setLocalRefs(ctx, clone, local); err != nil {
			return results, &syncer.LocalError{Err: err}
		}
	}
	if len(specs) == 0 {
		return results, nil
	}
	res, err := s.remote.Push(ctx, clone, req.Remote.URL, req.Remote.Cred, specs)
	if err != nil {
		return results, err
	}
	for ref, o := range res {
		results[ref] = syncer.Result{Outcome: o}
	}
	s.cleanup(ctx, clone, specs, res)
	return results, nil
}

// missing returns the commits of shas that the clone lacks.
func (s *Syncer) missing(ctx context.Context, clone string, shas []string) []string {
	if len(shas) == 0 {
		return nil
	}
	r, err := s.git.openReader(ctx, clone)
	var have []string
	if err == nil {
		have = r.commitsOf(shas)
		r.close()
	}
	var need []string
	for i, sha := range shas {
		if have == nil || have[i] == "" {
			need = append(need, sha)
		}
	}
	return need
}

// cleanup drops the local refs of the deletes that succeeded and collects garbage: a prune after a delete, else gc --auto.
func (s *Syncer) cleanup(ctx context.Context, clone string, specs []gitremote.PushSpec, res map[string]gitremote.Outcome) {
	gone := map[string]string{}
	for _, sp := range specs {
		if o, ok := res[sp.Ref]; sp.Commit == "" && ok && o == gitremote.OK {
			gone[sp.Ref] = ""
		}
	}
	if len(gone) > 0 {
		if err := s.git.setLocalRefs(ctx, clone, gone); err != nil {
			s.cfg.Log.Warn("drop local refs", "error", mirror.Sanitize(err))
		}
	}
	if err := s.git.gc(ctx, clone, len(gone) > 0); err != nil && ctx.Err() == nil {
		s.cfg.Log.Warn("git gc failed", "error", mirror.Sanitize(err))
	}
}

func (s *Syncer) PushSource(ctx context.Context, req syncer.PushSourceRequest) (map[string]gitremote.Outcome, error) {
	defer s.locked(req.Repo)()
	res, err := s.pushSourceOnce(ctx, req)
	if err != nil && ctx.Err() == nil && mirror.ErrorClass(err) == mirror.ClassLocal {
		s.wipe(req.Repo)
		res, err = s.pushSourceOnce(ctx, req)
	}
	return res, err
}

func (s *Syncer) pushSourceOnce(ctx context.Context, req syncer.PushSourceRequest) (map[string]gitremote.Outcome, error) {
	clone, err := s.ensureClone(ctx, req.Repo)
	if err != nil {
		return nil, &syncer.LocalError{Err: err}
	}
	var wanted []string
	byCommit := map[string]string{}
	for _, sp := range req.Specs {
		if sp.Commit != "" {
			wanted = append(wanted, sp.Commit)
			byCommit[sp.Commit] = sp.Ref
		}
	}
	var specs []string
	for _, sha := range s.missing(ctx, clone, wanted) {
		specs = append(specs, fmt.Sprintf(seedFetchSpec, byCommit[sha], localRef(byCommit[sha])))
	}
	if len(specs) > 0 {
		if err := s.git.fetch(ctx, clone, req.Origin.URL, req.Origin.Cred, specs); err != nil {
			return nil, &syncer.SourceError{Err: err, Transport: mirror.TransportFailure(err)}
		}
	}
	return s.remote.Push(ctx, clone, req.Target.URL, req.Target.Cred, req.Specs)
}

func (s *Syncer) SeedPlan(ctx context.Context, req syncer.SeedPlanRequest) ([]syncer.SeedPush, error) {
	defer s.locked(req.Repo)()
	out, err := s.planOnce(ctx, req)
	if err != nil && mirror.LocalGitFailure(err) {
		s.wipe(req.Repo)
		out, err = s.planOnce(ctx, req)
	}
	return out, err
}

func (s *Syncer) planOnce(ctx context.Context, req syncer.SeedPlanRequest) ([]syncer.SeedPush, error) {
	clone, err := s.ensureClone(ctx, req.Repo)
	if err != nil {
		return nil, err
	}
	tips, err := s.fetchRemoteRefs(ctx, req, clone)
	if err != nil {
		return nil, err
	}
	sort.Slice(tips, func(i, j int) bool {
		if tips[i].Time != tips[j].Time {
			return tips[i].Time < tips[j].Time
		}
		return tips[i].Git < tips[j].Git
	})
	var held, targetCommits []string
	for _, c := range req.TargetRefs {
		targetCommits = append(targetCommits, c)
	}
	reader, err := s.git.openReader(ctx, clone)
	if err != nil {
		return nil, err
	}
	defer reader.close()
	for i, have := range reader.commitsOf(targetCommits) {
		if have != "" {
			held = append(held, targetCommits[i])
		}
	}
	tipNames := make([]string, len(tips))
	for i, t := range tips {
		tipNames[i] = t.Tip
	}
	peeled := reader.commitsOf(tipNames)
	var plan []syncer.SeedPush
	for i, t := range tips {
		stored, _ := mirror.StoredRef(t.Git)
		if req.TargetRefs[stored] == t.Tip {
			continue
		}
		pushes, err := s.planRef(ctx, req, clone, reader, t, peeled[i], stored, &held)
		if err != nil {
			return nil, err
		}
		plan = append(plan, pushes...)
	}
	return plan, nil
}

// fetchRemoteRefs fetches every ref of the remote that a pattern matches and returns their tips.
func (s *Syncer) fetchRemoteRefs(ctx context.Context, req syncer.SeedPlanRequest, clone string) ([]seedTip, error) {
	onRemote, err := s.remote.List(ctx, req.Remote.URL, req.Remote.Cred)
	if err != nil {
		return nil, err
	}
	match := mirror.Entry{Refs: req.Patterns}.Matches
	var specs []string
	for git := range onRemote {
		if stored, ok := mirror.StoredRef(git); ok && match(stored) {
			specs = append(specs, fmt.Sprintf(seedFetchSpec, git, localRef(git)))
		}
	}
	sort.Strings(specs)
	for batch := range slices.Chunk(specs, fetchBatch) {
		if err := s.git.fetch(ctx, clone, req.Remote.URL, req.Remote.Cred, batch); err != nil {
			return nil, err
		}
	}
	all, err := s.git.seedTips(ctx, clone)
	if err != nil {
		return nil, err
	}
	var tips []seedTip
	for _, t := range all {
		if _, ok := onRemote[t.Git]; ok {
			if stored, ok := mirror.StoredRef(t.Git); ok && match(stored) {
				tips = append(tips, t)
			}
		}
	}
	return tips, nil
}

// planRef lists the pushes that move one ref of the target from its commit to the tip in chunks. held lists the commits that the target holds.
func (s *Syncer) planRef(ctx context.Context, req syncer.SeedPlanRequest, clone string, sizer *objReader, t seedTip, commit, stored string, held *[]string) ([]syncer.SeedPush, error) {
	var chain []string
	if commit != "" {
		var err error
		if chain, err = s.git.firstParents(ctx, clone, commit, *held); err != nil {
			return nil, err
		}
	}
	var probeErr error
	fits := func(from, to int) bool {
		not := slices.Clone(*held)
		if from >= 0 {
			not = append(not, chain[from])
		}
		ok, err := s.git.fitsPush(ctx, sizer, clone, chain[to], not, req.Limits.Objects, req.Limits.Packed, req.Limits.Inflated)
		if err != nil {
			probeErr = err
			return true
		}
		return ok
	}
	var steps []string
	for _, i := range syncer.PlanChunks(len(chain), fits) {
		steps = append(steps, chain[i])
	}
	if probeErr != nil {
		return nil, probeErr
	}
	if len(steps) == 0 || steps[len(steps)-1] != t.Tip {
		steps = append(steps, t.Tip)
	}
	lease := req.TargetRefs[stored]
	var out []syncer.SeedPush
	for _, step := range steps {
		out = append(out, syncer.SeedPush{Stored: stored, Git: t.Git, Lease: lease, Commit: step})
		lease = step
		*held = append(*held, step)
	}
	return out, nil
}
