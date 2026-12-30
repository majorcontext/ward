package land

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"go.majorcontext.com/motte/api"
	"go.majorcontext.com/motte/client"
	"go.majorcontext.com/motte/grant"

	"go.majorcontext.com/ward/internal/check"
	"go.majorcontext.com/ward/internal/token"
	"go.majorcontext.com/ward/internal/view"
)

// member is a land of a train, the head that its branch had when the train began, and the result of its trial land.
type member struct {
	l    *Land
	head string
	base string
	gen  int64
	item api.TrialItem
	// from is the commit that the change starts from and fromTree is its tree: the tip for the first member, the trial commit of the member before for a later one.
	from, fromTree string
	// unseen is set when the rule of the paths that no check reads holds for the member.
	unseen  bool
	checks  []check.Required
	views   []View
	diffIDs map[View]string
}

func (m *member) view(i int) View {
	if i < len(m.views) {
		return m.views[i]
	}
	return View{Tree: m.item.Tree, Commit: m.item.Tip, BaseTree: m.fromTree, Base: m.from}
}

// runTrain judges the lands of ls as one train. It asks motte for a trial land of their changes on the tip, one on the
// result of the one before, runs the checks of each resulting tree, and lands the longest prefix that passed, one motte
// land for each member, in order, each with the tree of its trial. A failure of a read, of the trial or of the check file
// applies to the first land only: the lands after it are judged when they are first.
func (s *Service) runTrain(ctx context.Context, k Key, ls []Land) error {
	reader, merger := s.client(grant.ScopeRead, k.Repo), s.client(grant.ScopeMerge, k.Repo, k.Ref)
	tip, err := reader.Ref(ctx, k.Ref)
	if err != nil {
		return s.conclude(ctx, &ls[0], s.refusal(ctx, err))
	}
	file, err := requiredChecks(ctx, reader, k.Repo, tip.Commit, check.Parse)
	checks := file.Checks
	var fileErr fileError
	missing := ""
	if err == nil {
		missing = s.missingCheck(k, checks)
	}
	switch {
	case missing != "":
		return s.conclude(ctx, &ls[0], requiredMissing(missing))
	case errors.As(err, &fileErr):
		return s.conclude(ctx, &ls[0], outcome{kind: failed, err: &Error{Code: CodeInvalid, Message: fileErr.Error()}})
	case err != nil:
		return s.conclude(ctx, &ls[0], s.refusal(ctx, err))
	case len(checks) > 0:
		if _, ok := s.checks.Runner(k.Repo); !ok {
			return s.conclude(ctx, &ls[0], s.refusal(ctx, check.ErrNoRunner))
		}
		if e := s.egressRefused(k.Repo, checks); e != nil {
			return s.conclude(ctx, &ls[0], outcome{kind: failed, err: e})
		}
	}
	ms, trialErr := s.trial(ctx, reader, merger, k, tip.Commit, ls)
	if trialErr.kind != proceed {
		return s.conclude(ctx, &ls[0], trialErr)
	}
	all, started := ms, false
	start := func() error {
		if started {
			return nil
		}
		err := s.starts(ctx, reader, tip.Commit, all)
		started = err == nil
		return err
	}
	ms, out := s.policies(ctx, reader, k, file, ms, start)
	if out.kind != proceed {
		return s.conclude(ctx, ms[0].l, out)
	}
	judged := slices.ContainsFunc(ms, func(m *member) bool { return len(m.checks) > 0 })
	if judged {
		if err := start(); err != nil {
			return s.conclude(ctx, ms[0].l, s.refusal(ctx, err))
		}
		if ms, out = s.views(ctx, reader, ms); out.kind != proceed {
			return s.conclude(ctx, ms[0].l, out)
		}
		if err := s.begin(ctx, ms); err != nil {
			return s.conclude(ctx, ms[0].l, s.storeFailure(ctx, err))
		}
	}
	return s.judgeAndLand(ctx, ms)
}

func (s *Service) resume(ctx context.Context, k Key, ls []Land) error {
	ms := make([]*member, len(ls))
	for i := range ls {
		t := ls[i].Trial
		ms[i] = &member{l: &ls[i], head: t.Head, base: t.Base, gen: t.Generation, item: api.TrialItem{Tree: t.Tree, Tip: t.Tip}, from: t.From, fromTree: t.FromTree, checks: t.Checks, views: t.Views}
	}
	var after []*Land
	for i, m := range ms {
		if name := s.missingCheck(k, m.checks); name != "" {
			if i == 0 {
				return s.conclude(ctx, ms[0].l, requiredMissing(name), lands(ms[1:])...)
			}
			ms, after = ms[:i], lands(ms[i:])
			break
		}
	}
	reader := s.client(grant.ScopeRead, k.Repo)
	trees := &view.Builder{Reader: reader}
	for i, m := range ms {
		_, out := s.leaves(ctx, reader, k, m.item)
		if out.kind == proceed {
			out = s.reservedChange(ctx, trees, k, m)
		}
		if out.kind == proceed {
			out = s.unseen(ctx, trees, m, func() (check.File, error) { return requiredChecks(ctx, reader, k.Repo, m.from, check.Parse) })
		}
		if e := s.egressRefused(k.Repo, m.checks); e != nil && out.kind == proceed {
			out = outcome{kind: failed, err: e}
		}
		if out.kind != proceed {
			if i == 0 {
				return s.conclude(ctx, ms[0].l, out, append(lands(ms[1:]), after...)...)
			}
			ms, after = ms[:i], append(lands(ms[i:]), after...)
			break
		}
	}
	if _, ok := s.checks.Runner(k.Repo); !ok {
		switch i := slices.IndexFunc(ms, func(m *member) bool { return len(m.checks) > 0 }); {
		case i == 0:
			return s.conclude(ctx, ms[0].l, s.refusal(ctx, check.ErrNoRunner), append(lands(ms[1:]), after...)...)
		case i > 0:
			return s.judgeAndLand(ctx, ms[:i], append(lands(ms[i:]), after...)...)
		}
	}
	return s.judgeAndLand(ctx, ms, after...)
}

func requiredMissing(name string) outcome {
	return missingIn("ref", name)
}

func missingIn(whose, name string) outcome {
	return outcome{kind: failed, err: &Error{Code: CodeRequired, Message: fmt.Sprintf("the check file of the %s has no check %q", whose, name), Details: map[string]any{"check": name}}}
}

func (s *Service) judgeAndLand(ctx context.Context, ms []*member, after ...*Land) error {
	repo := ms[0].l.Repo
	pass, out := len(ms), outcome{}
	if slices.ContainsFunc(ms, func(m *member) bool { return len(m.checks) > 0 }) {
		pass, out = s.judge(ctx, repo, ms)
		if out.kind == aborted {
			return out.storeErr
		}
		if out.kind == waiting {
			return errWait
		}
	}
	if out.kind == failed {
		if err := s.finish(ctx, ms[pass].l, out, append(lands(ms[pass+1:]), after...)...); err != nil {
			return err
		}
	}
	for i := range ms[:pass] {
		ms[i].l.Tree = ms[i].item.Tree
		out := s.moved(ctx, ms[i])
		if out.kind == proceed {
			out = s.land(ctx, ms[i].l, ms[i].base, ms[i].head, ms[i].gen)
		}
		if err := s.conclude(ctx, ms[i].l, out, append(lands(ms[i+1:pass]), after...)...); err != nil {
			return err
		}
		if ms[i].l.State != Landed {
			return nil
		}
	}
	return nil
}

// trial reads the branch of each land and makes the trial land. It returns the members that landed in the trial, up to the
// first change that did not. A first change that did not is the outcome that applies to the first land.
func (s *Service) trial(ctx context.Context, reader, merger *client.Client, k Key, tip string, ls []Land) ([]*member, outcome) {
	ctx, end := span(ctx, "ward.land.trial", attribute.Int("changes", len(ls)))
	var ms []*member
	var changes []api.TrialChange
	for i := range ls {
		branch, err := reader.Ref(ctx, ls[i].Branch)
		if err != nil {
			if i == 0 {
				end(err)
				if out, ok := s.deletedByALand(ctx, ls[0], err); ok {
					return nil, out
				}
				return nil, s.refusal(ctx, err)
			}
			break
		}
		if ls[i].Head != "" && ls[i].Head != branch.Commit {
			if i == 0 {
				end(nil)
				return nil, outcome{kind: failed, err: &Error{Code: CodeInvalid, Message: fmt.Sprintf("the branch is at the commit %s, and the request names the head %s", branch.Commit, ls[i].Head)}}
			}
			break
		}
		base, err := s.baseOf(ctx, reader, &ls[i], tip, branch.Commit)
		if err != nil {
			if i == 0 {
				end(err)
				return nil, s.refusal(ctx, err)
			}
			break
		}
		ms = append(ms, &member{l: &ls[i], head: branch.Commit, base: base, gen: branch.Generation})
		changes = append(changes, api.TrialChange{Head: branch.Commit, Base: base})
	}
	res, err := merger.LandTrial(ctx, k.Repo, api.TrialRequest{Tip: tip, Changes: changes})
	end(err)
	if err != nil {
		return nil, s.refusal(ctx, err)
	}
	if len(res.Items) != len(ms) {
		s.log.Error("land", "error", "the trial answered a different number of items")
		return nil, outcome{kind: failed, err: &Error{Code: CodeInternal, Message: "internal error"}}
	}
	for i, item := range res.Items {
		if item.Tip == "" {
			if i == 0 {
				return nil, trialFailure(s, item)
			}
			ms = ms[:i]
			break
		}
		ms[i].item = item
	}
	return ms, outcome{}
}

func (s *Service) deletedByALand(ctx context.Context, l Land, err error) (outcome, bool) {
	if !errors.Is(err, client.ErrNotFound) {
		return outcome{}, false
	}
	prev, at, ok, err := s.store.LastEndedLand(ctx, Key{l.Repo, l.Ref}, l.Branch)
	if err != nil {
		return s.storeFailure(ctx, err), true
	}
	if !ok || prev.State != Landed || !prev.BranchDeleted {
		return outcome{}, false
	}
	msg := fmt.Sprintf("the branch does not exist; land %s landed it and deleted it at %s", prev.ID, at.UTC().Format(time.RFC3339))
	return outcome{kind: failed, err: &Error{Code: CodeInvalid, Message: msg}}, true
}

// trialFailure maps a change that did not land in a trial to the end of its land.
func trialFailure(s *Service, item api.TrialItem) outcome {
	switch {
	case item.Conflict != nil:
		paths := item.Conflict.Paths
		if paths == nil {
			paths = []string{}
		}
		return outcome{kind: failed, err: &Error{Code: CodeConflict, Message: "the branch changes paths that changed on the ref", Details: map[string]any{"paths": paths}}}
	case item.Error != nil && refusedCode(item.Error.Code):
		return outcome{kind: failed, err: &Error{Code: CodeInvalid, Message: "the branch cannot land on the ref"}}
	}
	s.log.Error("land", "error", "a trial land failed")
	return outcome{kind: failed, err: &Error{Code: CodeInternal, Message: "internal error"}}
}

// policies sets the checks of each member and refuses a member that would leave a check file under which the ref cannot
// land again. The first member replaces the check file of the tip, and each later member the one of the trial commit before
// it, because a member that changes the file changes the rules of the members after it. The file of the trial commit of each
// member must parse and hold every required check. A first member whose file does not, or whose checks need a runner that the
// repository lacks, is the outcome that applies to it. A later one ends the train before it: it is judged when it is first,
// against the real tip. So is a member that would run an egress command that an earlier member of the train brings.
func (s *Service) policies(ctx context.Context, reader *client.Client, k Key, tip check.File, ms []*member, start func() error) ([]*member, outcome) {
	_, hasRunner := s.checks.Runner(k.Repo)
	landed, trees := tip.Checks, &view.Builder{Reader: reader}
	for i, m := range ms {
		if check.BringsEgress(landed, tip.Checks) {
			return ms[:i], outcome{}
		}
		left, out := s.leaves(ctx, reader, k, m.item)
		m.checks = check.Judging(tip.Checks, left.Checks)
		if out.kind == proceed && (len(m.checks) > 0 || len(s.reserved(k)) > 0) {
			if err := start(); err != nil {
				out = s.refusal(ctx, err)
			}
		}
		if out.kind == proceed {
			out = s.reservedChange(ctx, trees, k, m)
		}
		if out.kind == proceed {
			out = s.unseen(ctx, trees, m, func() (check.File, error) { return tip, nil })
		}
		if out.kind == proceed && len(m.checks) > 0 && !hasRunner {
			out = s.refusal(ctx, check.ErrNoRunner)
		}
		switch {
		case out.kind != proceed && i > 0:
			return ms[:i], outcome{}
		case out.kind != proceed:
			return ms, out
		}
		tip = left
	}
	return ms, outcome{}
}

// moved sets a member back to the queue when the ref left the tree that reservedChange and unseen compared with. Motte checks
// only the tree that a land makes, and a change can make the same tree on a tip where a reserved path, or a path that no
// check reads, has other content.
func (s *Service) moved(ctx context.Context, m *member) outcome {
	if !m.unseen && (m.l.Reserved || len(s.reserved(Key{m.l.Repo, m.l.Ref})) == 0) {
		return outcome{}
	}
	reader := s.client(grant.ScopeRead, m.l.Repo)
	tip, err := reader.Ref(ctx, m.l.Ref)
	if err != nil {
		return s.refusal(ctx, err)
	}
	c, err := reader.Commit(ctx, tip.Commit)
	switch {
	case err != nil:
		return s.refusal(ctx, err)
	case c.Tree != m.fromTree:
		return outcome{kind: retry, retryCode: CodeStale}
	}
	return outcome{}
}

func wide(c check.Required) bool { return len(c.Inputs) == 0 }

// unseen fails a member whose change touches a path that no check of its land reads: with inputs on every check, such a
// change would land with no check run. Only the checks that the replaced check file names decide whether the rule holds
// and read the directory of the check file, so a change cannot bring the one check that reads its own new file. A path
// below a directory that the replaced file names in unchecked counts as read. A name that the change adds does not, and
// the directory of the check file never does.
func (s *Service) unseen(ctx context.Context, trees *view.Builder, m *member, replaced func() (check.File, error)) outcome {
	if !slices.ContainsFunc(m.checks, func(c check.Required) bool { return !wide(c) }) {
		return outcome{}
	}
	file, err := replaced()
	if err != nil {
		return s.refusal(ctx, err)
	}
	var old []check.Required
	for _, c := range m.checks {
		if slices.ContainsFunc(file.Checks, func(r check.Required) bool { return r.Name == c.Name }) {
			old = append(old, c)
		}
	}
	if len(old) == 0 || slices.ContainsFunc(old, wide) {
		return outcome{}
	}
	m.unseen = true
	home := path.Dir(check.FilePath)
	p, err := trees.Unseen(ctx, m.fromTree, m.item.Tree, "", func(p string, dir bool) (inside, above bool) {
		readers := m.checks
		if p == home || strings.HasPrefix(p, home+"/") {
			readers = old
		}
		for _, c := range readers {
			in, ab := check.MatchInputs(c.Inputs, p)
			inside, above = inside || in || wide(c), above || ab
		}
		return inside || dir && p != home && slices.Contains(file.Unchecked, p), above
	})
	switch {
	case err != nil:
		return s.refusal(ctx, err)
	case p != "":
		msg := fmt.Sprintf("the change touches %q, and no check of this land has that path in its inputs: add the path to the inputs of a check, or have a check without inputs; a check that reads %s must be on the ref before this land", p, home)
		return outcome{kind: failed, err: &Error{Code: CodeInvalid, Message: msg, Details: map[string]any{"path": p}}}
	}
	return outcome{}
}

// reservedChange fails a member that changes a reserved path of the ref when its land may not. It compares the entry of the
// path in the two trees, so a path that changes its kind or goes away is a change too.
func (s *Service) reservedChange(ctx context.Context, trees *view.Builder, k Key, m *member) outcome {
	if m.l.Reserved {
		return outcome{}
	}
	for _, p := range s.reserved(k) {
		before, err := trees.Entry(ctx, m.fromTree, p)
		if err != nil {
			return s.refusal(ctx, err)
		}
		after, err := trees.Entry(ctx, m.item.Tree, p)
		if err != nil {
			return s.refusal(ctx, err)
		}
		if before != after {
			msg := fmt.Sprintf("the change changes the reserved path %q, and only a token with the scope %s may change it on this ref", p, token.ScopeLandReserved)
			return outcome{kind: failed, err: &Error{Code: CodeReserved, Message: msg, Details: map[string]any{"path": p, "scope": string(token.ScopeLandReserved)}}}
		}
	}
	return outcome{}
}

// leaves reads the check file that a member would leave on the ref, at the trial commit of the member. A file that does not
// parse, breaks a rule, lacks a required check or leaves a directory uncovered fails the member.
func (s *Service) leaves(ctx context.Context, reader *client.Client, k Key, item api.TrialItem) (check.File, outcome) {
	file, err := requiredChecks(ctx, reader, k.Repo, item.Tip, check.ParseFile)
	checks := file.Checks
	var fileErr fileError
	switch {
	case errors.As(err, &fileErr):
		return check.File{}, outcome{kind: failed, err: &Error{Code: CodeInvalid, Message: "the check file of the change: " + fileErr.Error()}}
	case err != nil:
		return check.File{}, s.refusal(ctx, err)
	}
	if name := s.missingCheck(k, checks); name != "" {
		return check.File{}, missingIn("change", name)
	}
	if e := s.egressRefused(k.Repo, checks); e != nil {
		e.Message = "the check file of the change: " + e.Message
		return check.File{}, outcome{kind: failed, err: e}
	}
	if file.HasInputs() {
		dirs, err := (&view.Builder{Reader: reader}).Directories(ctx, item.Tree)
		if err != nil {
			return check.File{}, s.refusal(ctx, err)
		}
		if d, found := file.Uncovered(dirs); found {
			return check.File{}, outcome{kind: failed, err: &Error{Code: CodeInvalid, Message: fmt.Sprintf("the check file of the change: the top-level directory %q is not in the inputs of a check and not in \"unchecked\"", d)}}
		}
	}
	return file, outcome{}
}

// starts sets the commit and the tree that each member starts from.
func (s *Service) starts(ctx context.Context, reader *client.Client, tip string, ms []*member) error {
	c, err := reader.Commit(ctx, tip)
	if err != nil {
		return err
	}
	from, fromTree := tip, c.Tree
	for _, m := range ms {
		m.from, m.fromTree = from, fromTree
		from, fromTree = m.item.Tip, m.item.Tree
	}
	return nil
}

func makeViews(ctx context.Context, b *view.Builder, m *member) error {
	if !slices.ContainsFunc(m.checks, func(c check.Required) bool { return len(c.Inputs) > 0 }) {
		return nil
	}
	views := make([]View, len(m.checks))
	for i, c := range m.checks {
		v := m.view(i)
		if len(c.Inputs) > 0 {
			var err error
			if v.Tree, v.Commit, err = b.Make(ctx, v.Tree, c.Inputs); err != nil {
				return err
			}
			if v.BaseTree, v.Base, err = b.Make(ctx, v.BaseTree, c.Inputs); err != nil {
				return err
			}
		}
		views[i] = v
	}
	m.views = views
	return nil
}

func (s *Service) views(ctx context.Context, reader *client.Client, ms []*member) ([]*member, outcome) {
	repo := ms[0].l.Repo
	b := &view.Builder{Reader: reader, Importer: s.client(grant.ScopeImport, repo)}
	for i, m := range ms {
		err := makeViews(ctx, b, m)
		made := err == nil
		if made {
			err = b.Store(ctx)
		}
		switch {
		case err == nil:
		case i > 0:
			return ms[:i], outcome{}
		case made && (errors.Is(err, client.ErrUnauthorized) || errors.Is(err, client.ErrRepoForbidden)):
			return ms, outcome{kind: failed, err: &Error{Code: CodeInvalid, Message: "a check has inputs, and the motte key of ward lacks the scope import that stores its view"}}
		default:
			return ms, s.refusal(ctx, err)
		}
	}
	return ms, outcome{}
}

// begin sets each member to checking on the tree of its trial. A member that was checking this tree keeps its mark for the
// fails, so a fail from before a restart still ends it. The others take a new mark, and show each pass that is there already as reused.
func (s *Service) begin(ctx context.Context, ms []*member) error {
	var fresh int64
	for _, m := range ms {
		if m.l.State == Checking && m.l.Tree == m.item.Tree && len(m.l.Checks) == len(m.checks) {
			continue
		}
		if fresh == 0 {
			var err error
			if fresh, err = s.checks.Mark(ctx); err != nil {
				return err
			}
		}
		m.l.Mark, m.l.Tree, m.l.Call, m.l.Checks = fresh, m.item.Tree, nil, make([]CheckState, len(m.checks))
		for i, c := range m.checks {
			st := s.initialState(Key{m.l.Repo, m.l.Ref}, c.Name)
			st.Tree, st.View = m.view(i).Tree, len(c.Inputs) > 0
			if st.State != check.Waived {
				v, _, err := s.verdict(ctx, m, i)
				if err != nil {
					return err
				}
				if v.State == check.Pass || v.State == check.Flaky {
					st.State, st.RequestID, st.Reused = v.State, v.Result.RequestID, true
				}
			}
			m.l.Checks[i] = st
		}
	}
	cs := make([]change, len(ms))
	for i, m := range ms {
		m.l.Trial = &Trial{Head: m.head, Base: m.base, Generation: m.gen, Tree: m.item.Tree, Tip: m.item.Tip, From: m.from, FromTree: m.fromTree, Checks: m.checks, Views: m.views}
		cs[i] = change{m.l, Checking}
	}
	return s.saveAll(ctx, cs...)
}

// conclude applies the end of one pass to a land: it records an end, counts a retry, or keeps a call that had no answer. Unless
// the land landed, it sets the lands of rest back to the queue in the same transaction.
func (s *Service) conclude(ctx context.Context, l *Land, out outcome, rest ...*Land) error {
	switch out.kind {
	case aborted:
		return out.storeErr
	case landed, failed:
		return s.finish(ctx, l, out, rest...)
	case retry:
		if out.keepCall {
			l.Call.NotBefore = s.clock.Now().Add(callPause)
			return s.saveAll(ctx, append([]change{{l, l.State}}, queued(rest)...)...)
		}
		if l.Retries >= maxRetries {
			return s.finish(ctx, l, outcome{kind: failed, err: &Error{Code: out.retryCode, Message: "the ref kept moving or motte kept timing out"}}, rest...)
		}
		l.Retries++
		l.Call = nil
		return s.saveAll(ctx, append([]change{{l, Queued}}, queued(rest)...)...)
	}
	return nil
}

func lands(ms []*member) []*Land {
	ls := make([]*Land, len(ms))
	for i, m := range ms {
		ls[i] = m.l
	}
	return ls
}

// refusedCode reports whether a trial item with this code says that the change itself cannot land.
func refusedCode(c api.Code) bool {
	return c == api.CodeLandInvalid || c == api.CodeNotFound || c == api.CodeObjectTooLarge
}
