// Package fakesyncer is a syncer.Syncer over an in-memory commit graph. It reads no object and starts no process.
package fakesyncer

import (
	"context"
	"fmt"
	"github.com/majorcontext/ward/internal/syncer"
	"sort"
	"sync"

	"github.com/majorcontext/ward/internal/gitremote"
	"github.com/majorcontext/ward/internal/gitremote/fakeremote"
	"github.com/majorcontext/ward/internal/mirror"
)

// World is the commits and the refs of the stores that the instances share. Each commit is one object.
type World struct {
	mu      sync.Mutex
	Remote  *fakeremote.Remote
	parents map[string][]string
	has     map[string]map[string]bool
	broken  bool
}

func NewWorld() *World {
	return &World{Remote: fakeremote.New(), parents: map[string][]string{}, has: map[string]map[string]bool{}}
}

func (w *World) Commit(parents ...string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	sha := fmt.Sprintf("%040x", len(w.parents)+1)
	w.parents[sha] = parents
	return sha
}

// Publish makes the commit and its history reachable at ref of the store at url.
func (w *World) Publish(url, ref, commit string) {
	w.add(url, commit)
	_, _ = w.Remote.Push(context.Background(), "", url, gitremote.Cred{}, []gitremote.PushSpec{{Ref: ref, Commit: commit}})
}

func (w *World) add(url, commit string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.has[url] == nil {
		w.has[url] = map[string]bool{}
	}
	var walk func(string)
	walk = func(c string) {
		if c == "" || w.has[url][c] {
			return
		}
		w.has[url][c] = true
		for _, p := range w.parents[c] {
			walk(p)
		}
	}
	walk(commit)
}

func (w *World) holds(url, commit string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.has[url][commit]
}

// Syncer is one instance: it has a clone cache of its own.
type Syncer struct {
	w      *World
	mu     sync.Mutex
	clones map[string]map[string]bool
}

var _ syncer.Syncer = (*Syncer)(nil)

func New(w *World) *Syncer { return &Syncer{w: w, clones: map[string]map[string]bool{}} }

func (s *Syncer) fetch(repo, from string, commits []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.clones[repo] == nil {
		s.clones[repo] = map[string]bool{}
	}
	for _, c := range commits {
		if s.clones[repo][c] {
			continue
		}
		if !s.w.holds(from, c) {
			return fmt.Errorf("%s is not at %s", c, from)
		}
		s.clones[repo][c] = true
	}
	return nil
}

func commitsOf(specs []gitremote.PushSpec) []string {
	var out []string
	for _, sp := range specs {
		if sp.Commit != "" {
			out = append(out, sp.Commit)
		}
	}
	return out
}

func (w *World) BreakRemote() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.broken = true
}

func (s *Syncer) send(ctx context.Context, url string, specs []gitremote.PushSpec) (map[string]gitremote.Outcome, error) {
	s.w.mu.Lock()
	broken := s.w.broken
	s.w.mu.Unlock()
	if broken {
		return nil, fmt.Errorf("the remote is down")
	}
	res, err := s.w.Remote.Push(ctx, "", url, gitremote.Cred{}, specs)
	for _, sp := range specs {
		if res[sp.Ref] == gitremote.OK && sp.Commit != "" {
			s.w.add(url, sp.Commit)
		}
	}
	return res, err
}

func (s *Syncer) Push(ctx context.Context, req syncer.PushRequest) (map[string]syncer.Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	results := map[string]syncer.Result{}
	var specs []gitremote.PushSpec
	var need []string
	for _, c := range commitsOf(req.Specs) {
		s.mu.Lock()
		have := s.clones[req.Repo][c]
		s.mu.Unlock()
		if !have {
			need = append(need, c)
		}
	}
	failed := map[string]*syncer.SourceError{}
	if len(need) > 0 {
		_, credErr := req.Source.Cred(ctx)
		for _, c := range need {
			if credErr != nil {
				failed[c] = &syncer.SourceError{Err: credErr}
			} else if err := s.fetch(req.Repo, req.Source.URL, []string{c}); err != nil {
				failed[c] = &syncer.SourceError{Err: err, Transport: true}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, sp := range req.Specs {
		if se, ok := failed[sp.Commit]; ok {
			results[sp.Ref] = syncer.Result{Err: se}
		} else {
			specs = append(specs, sp)
		}
	}
	if len(specs) == 0 {
		return results, nil
	}
	res, err := s.send(ctx, req.Remote.URL, specs)
	for _, sp := range specs {
		if err != nil {
			results[sp.Ref] = syncer.Result{Err: err}
		} else {
			results[sp.Ref] = syncer.Result{Outcome: res[sp.Ref]}
		}
	}
	return results, nil
}

func (s *Syncer) PushSource(ctx context.Context, req syncer.PushSourceRequest) (map[string]gitremote.Outcome, error) {
	if err := s.fetch(req.Repo, req.Origin.URL, commitsOf(req.Specs)); err != nil {
		return nil, &syncer.SourceError{Err: err, Transport: true}
	}
	return s.send(ctx, req.Target.URL, req.Specs)
}

func (s *Syncer) SeedPlan(ctx context.Context, req syncer.SeedPlanRequest) ([]syncer.SeedPush, error) {
	onRemote, err := s.w.Remote.List(ctx, req.Remote.URL, gitremote.Cred{})
	if err != nil {
		return nil, err
	}
	match := mirror.Entry{Refs: req.Patterns}.Matches
	var gits []string
	for git := range onRemote {
		if stored, ok := mirror.StoredRef(git); ok && match(stored) {
			gits = append(gits, git)
		}
	}
	sort.Strings(gits)
	held := map[string]bool{}
	for _, c := range req.TargetRefs {
		s.w.mu.Lock()
		for _, a := range s.w.ancestors(c) {
			held[a] = true
		}
		s.w.mu.Unlock()
	}
	var plan []syncer.SeedPush
	for _, git := range gits {
		stored, _ := mirror.StoredRef(git)
		tip := onRemote[git]
		if req.TargetRefs[stored] == tip {
			continue
		}
		if err := s.fetch(req.Repo, req.Remote.URL, []string{tip}); err != nil {
			return nil, err
		}
		s.w.mu.Lock()
		chain := s.w.firstParents(tip, held)
		s.w.mu.Unlock()
		lease := req.TargetRefs[stored]
		var steps []string
		fits := func(from, to int) bool {
			s.w.mu.Lock()
			defer s.w.mu.Unlock()
			have := map[string]bool{}
			for h := range held {
				have[h] = true
			}
			if from >= 0 {
				for _, a := range s.w.ancestors(chain[from]) {
					have[a] = true
				}
			}
			n := 0
			for _, a := range s.w.ancestors(chain[to]) {
				if !have[a] {
					n++
				}
			}
			return n <= req.Limits.Objects
		}
		for _, i := range syncer.PlanChunks(len(chain), fits) {
			steps = append(steps, chain[i])
		}
		if len(steps) == 0 || steps[len(steps)-1] != tip {
			steps = append(steps, tip)
		}
		for _, step := range steps {
			plan = append(plan, syncer.SeedPush{Stored: stored, Git: git, Lease: lease, Commit: step})
			lease = step
			s.w.mu.Lock()
			for _, a := range s.w.ancestors(step) {
				held[a] = true
			}
			s.w.mu.Unlock()
		}
	}
	return plan, nil
}

func (w *World) ancestors(c string) []string {
	var out []string
	seen := map[string]bool{}
	var walk func(string)
	walk = func(c string) {
		if c == "" || seen[c] {
			return
		}
		seen[c] = true
		out = append(out, c)
		for _, p := range w.parents[c] {
			walk(p)
		}
	}
	walk(c)
	return out
}

func (w *World) firstParents(tip string, held map[string]bool) []string {
	var chain []string
	for c := tip; c != "" && !held[c]; {
		chain = append([]string{c}, chain...)
		if ps := w.parents[c]; len(ps) > 0 {
			c = ps[0]
		} else {
			c = ""
		}
	}
	return chain
}

func (s *Syncer) Trim(context.Context) (syncer.CacheState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for _, c := range s.clones {
		n += int64(len(c))
	}
	return syncer.CacheState{Bytes: n}, nil
}
