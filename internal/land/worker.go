package land

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"slices"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"go.majorcontext.com/motte/api"
	"go.majorcontext.com/motte/client"
	"go.majorcontext.com/motte/grant"

	"go.majorcontext.com/ward/wardapi"

	"go.majorcontext.com/ward/internal/check"
	"go.majorcontext.com/ward/internal/mottediff"
	"go.majorcontext.com/ward/internal/mottegrant"
	"go.majorcontext.com/ward/internal/view"
	"go.majorcontext.com/ward/runnerdiff"
)

// errCheckEnd marks the span of a check wait that ended in a failed check or a store error.
var errCheckEnd = errors.New("land: the checks did not pass")

// maxRetries is the number of times that a land goes back to the first step.
const maxRetries = 8

type kind int

const (
	proceed kind = iota
	aborted
	waiting
	retry
	failed
	landed
)

// outcome is the end of one pass over the steps of a land.
type outcome struct {
	kind      kind
	err       *Error
	retryCode wardapi.Code
	// keepCall marks a land call that ended with no definite answer of motte. The retry repeats the stored call with the same
	// id, because motte may have done it, and it does not count toward maxRetries.
	keepCall  bool
	storeErr  error
	landed    api.LandResponse
	branchGen int64
}

// callPause is the time between two sends of the same land call that had no definite answer.
const callPause = 2 * time.Second

// noAnswer reports whether err leaves open that motte did the land call: vcs_land_timeout, a passed deadline, a failure of
// transport, or a 5xx answer. A local fault and any other 4xx answer are not in the class, so refusal gives them their code.
func noAnswer(err error) bool {
	var wire *client.Error
	if errors.Is(err, client.ErrLandTimeout) {
		return true
	}
	if errors.As(err, &wire) {
		return wire.Status >= 500
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	var opErr *net.OpError
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &opErr)
}

// storeFailure ends the attempt with no change to the land, so that a restart or the next land of the ref resumes it. The
// read of a verdict also reads motte for a diff ID, and a repeat of a final refusal would block the ref.
func (s *Service) storeFailure(ctx context.Context, err error) outcome {
	if ctx.Err() != nil {
		return outcome{kind: aborted}
	}
	if out, ok := homeElsewhere(err); ok {
		return out
	}
	return outcome{kind: aborted, storeErr: err}
}

func (s *Service) diffID(ctx context.Context, repo, baseTree, tree string) (string, error) {
	id, err := runnerdiff.ID(ctx, mottediff.Source{C: s.client(grant.ScopeRead, repo)}, baseTree, tree, s.cfg.DiffEntries)
	if errors.Is(err, runnerdiff.ErrTooLarge) || errors.Is(err, runnerdiff.ErrNoBase) {
		return "", nil
	}
	return id, err
}

// motteHomeElsewhere has no constant and no sentinel in the version of the motte module that ward requires.
const motteHomeElsewhere api.Code = "vcs_home_elsewhere"

func homeElsewhere(err error) (outcome, bool) {
	var wire *client.Error
	if !errors.As(err, &wire) || wire.Code != motteHomeElsewhere {
		return outcome{}, false
	}
	e := &Error{Code: CodeHome, Message: "the home of the repository is another server: land the change there"}
	if home, _ := wire.Details["home"].(string); home != "" {
		e.Message = fmt.Sprintf("the home of the repository is the server %q: land the change there", home)
		e.Details = map[string]any{"home": home}
	}
	return outcome{kind: failed, err: e}, true
}

// refusal maps an error of motte to the end of the attempt.
func (s *Service) refusal(ctx context.Context, err error) outcome {
	if out, ok := homeElsewhere(err); ok && ctx.Err() == nil {
		return out
	}
	switch {
	case ctx.Err() != nil:
		return outcome{kind: aborted}
	case errors.Is(err, client.ErrLandConflict):
		paths := client.ConflictPaths(err)
		if paths == nil {
			paths = []string{}
		}
		return outcome{kind: failed, err: &Error{Code: CodeConflict, Message: "the branch changes paths that changed on the ref", Details: map[string]any{"paths": paths}}}
	case errors.Is(err, client.ErrLandInvalid), errors.Is(err, ErrNoMergeBase), errors.Is(err, client.ErrNotFound), errors.Is(err, client.ErrObjectTooLarge):
		return outcome{kind: failed, err: &Error{Code: CodeInvalid, Message: "the branch cannot land on the ref"}}
	case errors.Is(err, view.ErrNotCanonical), errors.Is(err, view.ErrTooLarge):
		return outcome{kind: failed, err: &Error{Code: CodeInvalid, Message: err.Error()}}
	case errors.Is(err, client.ErrLandStale):
		return outcome{kind: retry, retryCode: CodeStale}
	case errors.Is(err, client.ErrLandTimeout), errors.Is(err, context.DeadlineExceeded):
		return outcome{kind: retry, retryCode: CodeTimeout}
	case errors.Is(err, check.ErrNoRunner):
		return outcome{kind: failed, err: &Error{Code: CodeInvalid, Message: "the ref has required checks and the repository has no runner"}}
	}
	s.log.Error("land", "error", err.Error())
	return outcome{kind: failed, err: &Error{Code: CodeInternal, Message: "internal error"}}
}

// verdict reads the verdict of check ci of m, and the diff ID that its key needs.
func (s *Service) verdict(ctx context.Context, m *member, ci int) (check.Verdict, string, error) {
	on, c := m.view(ci), m.checks[ci].Check
	diffID, read := m.diffIDs[on]
	if c.Key == check.KeyDiff && !read {
		var err error
		if diffID, err = s.diffID(ctx, m.l.Repo, on.BaseTree, on.Tree); err != nil {
			return check.Verdict{}, "", err
		}
		if m.diffIDs == nil {
			m.diffIDs = map[View]string{}
		}
		m.diffIDs[on] = diffID
	}
	v, err := s.checks.Verdict(ctx, m.l.Repo, on.Tree, on.BaseTree, diffID, c, m.l.Mark)
	return v, diffID, err
}

func (s *Service) judge(ctx context.Context, repo string, ms []*member) (pass int, out outcome) {
	asked := map[string]string{}
	ctx, end := span(ctx, "ward.land.checks", attribute.Int("trees", len(ms)))
	defer func() {
		var err error
		if out.kind == failed || out.storeErr != nil {
			err = errCheckEnd
		}
		end(err, attribute.Int("passed", pass), attribute.Bool("aborted", out.kind == aborted))
	}()
	pending, failure, failAt := false, outcome{}, -1
	for i, m := range ms {
		dirty, waits := false, false
		for ci, c := range m.checks {
			before := m.l.Checks[ci]
			st := s.initialState(Key{repo, m.l.Ref}, c.Name)
			st.Tree, st.View = before.Tree, before.View
			if st.State == check.Waived {
				dirty = dirty || before != st
				m.l.Checks[ci] = st
				continue
			}
			on := m.view(ci)
			v, diffID, err := s.verdict(ctx, m, ci)
			if err != nil {
				return 0, s.storeFailure(ctx, err)
			}
			st.State, st.RequestID, st.Reused = v.State, v.Result.RequestID, before.Reused
			switch {
			case v.State == check.Fail && failAt < 0:
				failAt = i
				failure = outcome{kind: failed, err: &Error{Code: CodeCheckFailed, Message: fmt.Sprintf("check %q failed", c.Name),
					Details: map[string]any{"check": c.Name, "tree": on.Tree, "summary": v.Result.Summary, "log_url": v.Result.LogURL}}}
			case v.State == check.Pending && failAt < 0:
				waits = true
				keyTree, keyBase := check.ResultKey(c.Check, on.Tree, on.BaseTree, diffID)
				key := keyTree + " " + c.Hash() + " " + keyBase
				if _, ok := asked[key]; !ok {
					if asked[key], err = s.checks.EnsureAfter(ctx, m.l.Mark, repo, on.Tree, on.Commit, on.Base, on.BaseTree, diffID, c.Check); err != nil {
						return 0, s.storeFailure(ctx, err)
					}
				}
				st.RequestID = asked[key]
			}
			if st.Tree == "" {
				st.RequestID = ""
			}
			dirty = dirty || before != st
			m.l.Checks[ci] = st
		}
		if dirty {
			if err := s.save(ctx, m.l, m.l.State); err != nil {
				return 0, s.storeFailure(ctx, err)
			}
		}
		if failAt >= 0 {
			break
		}
		pending = pending || waits
	}
	switch {
	case failAt >= 0 && !pending:
		return failAt, failure
	case failAt < 0 && !pending:
		return len(ms), outcome{}
	}
	return 0, outcome{kind: waiting}
}

// land is step 5. It stores the call before it sends it, so that a restart repeats the same call.
func (s *Service) land(ctx context.Context, l *Land, base, head string, branchGen int64) outcome {
	l.Attempt++
	l.Call = &Call{Base: base, Head: head, Tree: l.Tree, BranchGen: branchGen}
	if err := s.save(ctx, l, Landing); err != nil {
		return s.storeFailure(ctx, err)
	}
	return s.send(ctx, l)
}

// send is the land call of motte. Motte moves the ref only when the tree of the land is the tree that the checks judged,
// and it answers a repeat of the same id with the first result.
func (s *Service) send(ctx context.Context, l *Land) outcome {
	c := l.Call
	ctx, end := span(ctx, "ward.land.send", attribute.Int("attempt", l.Attempt))
	res, err := s.merger(l, l.Ref).Land(ctx, l.Repo, api.LandRequest{ID: fmt.Sprintf("%s-%d", l.ID, l.Attempt), Ref: l.Ref, Base: c.Base, Head: c.Head, ExpectTree: c.Tree})
	end(err)
	if err != nil && ctx.Err() == nil && noAnswer(err) {
		return outcome{kind: retry, retryCode: CodeTimeout, keepCall: true}
	}
	if err != nil {
		return s.refusal(ctx, err)
	}
	return outcome{kind: landed, landed: res, branchGen: c.BranchGen}
}

type change struct {
	l  *Land
	st State
}

func queued(ls []*Land) []change {
	cs := make([]change, len(ls))
	for i, l := range ls {
		cs[i] = change{l, Queued}
	}
	return cs
}

func (s *Service) saveAll(ctx context.Context, cs ...change) error {
	ls := make([]Land, len(cs))
	for i, c := range cs {
		c.l.State = c.st
		if c.st == Queued {
			c.l.Trial = nil
		}
		ls[i] = *c.l
	}
	return s.store.SaveLands(ctx, ls...)
}

func (s *Service) save(ctx context.Context, l *Land, st State) error {
	return s.saveAll(ctx, change{l, st})
}

// deletable reports whether the branch of a landed land may go: it is a branch, no ref that a land may target and no protected ref of
// motte. A merge grant writes a protected ref, so ward reads the patterns first, and it keeps the branch when it cannot read.
func (s *Service) deletable(ctx context.Context, l *Land) bool {
	if l.Branch == l.Ref || s.RefAllowed(l.Branch) || !ValidBranch(l.Branch) {
		return false
	}
	patterns, err := mottegrant.ReadFirst(ctx, client.DefaultBudget, l.Repo, func(ctx context.Context, scope grant.Scope, repo string) ([]string, error) {
		return s.client(scope, repo).ProtectedRefs(ctx, l.Repo)
	})
	if err != nil {
		s.log.Warn("land: the branch stays", "land", l.ID, "branch", l.Branch, "error", err.Error())
		return false
	}
	return !slices.ContainsFunc(patterns, func(p string) bool { return RefMatches(p, l.Branch) })
}

// finish deletes the branch of a landed land, and records the end. After a failed land it sets the lands of rest back to the
// queue in the same transaction.
func (s *Service) finish(ctx context.Context, l *Land, out outcome, rest ...*Land) error {
	if out.kind == landed {
		l.Tip, l.Generation, l.FastForward, l.Commits = out.landed.Tip, out.landed.Generation, out.landed.FastForward, out.landed.Commits
		if l.Commits == nil {
			l.Commits = []api.LandedCommit{}
		}
		if l.DeleteBranch && s.deletable(ctx, l) {
			err := s.merger(l, l.Branch).DeleteRef(ctx, l.Branch, out.branchGen)
			if l.BranchDeleted = err == nil; err != nil {
				s.log.Warn("land: the branch stays", "land", l.ID, "branch", l.Branch, "error", err.Error())
			}
		}
		return s.save(ctx, l, Landed)
	}
	l.Error = out.err
	return s.saveAll(ctx, append([]change{{l, Failed}}, queued(rest)...)...)
}
