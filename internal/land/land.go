// Package land lands a motte branch on a ref through a per-ref queue. A ref only ever holds a tree that passed its checks.
package land

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"go.majorcontext.com/motte/api"
	"go.majorcontext.com/motte/client"
	"go.majorcontext.com/motte/grant"
	"go.majorcontext.com/motte/meta"
	"go.majorcontext.com/motte/signing"

	"go.majorcontext.com/ward/internal/check"
	"go.majorcontext.com/ward/internal/mottegrant"
	"go.majorcontext.com/ward/internal/workflow"
	"go.majorcontext.com/ward/wardapi"
)

const (
	// MaxWait is the longest wait of a read of a land.
	MaxWait = 60 * time.Second
	// DefaultReadBudget is the time limit of one read of motte. A replica that opens its packs on first use needs more than
	// the 2 s default of the client. The limit stays below the 35 s that the client gives a land call.
	DefaultReadBudget = 10 * time.Second
	DefaultMaxOpen    = 200
	// OwnerOpenFactor times the limit of one repository is the most open lands of one owner over all repositories. The limit
	// of a repository alone would let one key fill every repository at once, and one count for the key alone lets a token of
	// one repository fill the count of all.
	OwnerOpenFactor = 5
	// trainMax is the most lands that one trial land and one round of checks judge.
	trainMax = 8
)

var tracer = otel.Tracer("go.majorcontext.com/ward/internal/land")

// span starts a child span of ctx. The function that it returns ends the span with err and attrs.
func span(ctx context.Context, name string, attrs ...attribute.KeyValue) (context.Context, func(err error, attrs ...attribute.KeyValue)) {
	ctx, sp := tracer.Start(ctx, name, trace.WithAttributes(attrs...))
	return ctx, func(err error, attrs ...attribute.KeyValue) {
		sp.SetAttributes(attrs...)
		if err != nil && !errors.Is(err, errWait) && !errors.Is(err, ErrStopped) {
			sp.AddEvent("exception", trace.WithAttributes(attribute.String("exception.type", fmt.Sprintf("%T", err))))
			sp.SetStatus(codes.Error, "error")
		}
		sp.End()
	}
}

// Config says how ward reaches motte and signs its grants.
type Config struct {
	URL string
	Kid string
	Key *signing.Private
	// ReadBudget is the time limit of one read of motte. Zero means DefaultReadBudget.
	ReadBudget time.Duration
	// Refs lists the ref patterns that a land may name: a stored ref name, or a prefix that ends in *. Nil means main only.
	Refs []string
	// Required lists the checks that the check file must hold for a land onto a matching ref.
	Required    []Requirement
	Reserved    []Reservation
	Waivers     []Waiver
	DiffEntries int
	// MaxOpen is the most lands of one owner in one repository that have not ended. Zero means DefaultMaxOpen.
	MaxOpen int
}

// Requirement says that the check file that judges a land of Repo onto a ref that Ref names must have a check of each name
// in Checks. Ref is a stored ref name, or a prefix that ends in *.
type Requirement struct {
	Repo   string   `json:"repo"`
	Ref    string   `json:"ref"`
	Checks []string `json:"checks"`
}

// Reservation keeps Paths, and each path below one, of the refs of Repo that Ref names for a land whose Reserved is set. Ref
// is a stored ref name, or a prefix that ends in *.
type Reservation struct {
	Repo  string   `json:"repo"`
	Ref   string   `json:"ref"`
	Paths []string `json:"paths"`
}

func (s *Service) reserved(k Key) []string {
	var paths []string
	for _, r := range s.cfg.Reserved {
		if r.Repo == k.Repo && RefMatches(r.Ref, k.Ref) {
			paths = append(paths, r.Paths...)
		}
	}
	return paths
}

// Waiver says that ward does not ask for the checks named in Checks of a land of Repo onto a ref that Ref names before Until.
type Waiver struct {
	Repo   string
	Ref    string
	Checks []string
	Until  time.Time
}

// RefMatches reports whether pattern, a ref name or a prefix that ends in *, names ref.
func RefMatches(pattern, ref string) bool {
	if prefix, wild := strings.CutSuffix(pattern, "*"); wild {
		return strings.HasPrefix(ref, prefix)
	}
	return pattern == ref
}

// missingCheck returns the name of the first required check of the land target that checks lacks, or the empty string.
func (s *Service) missingCheck(k Key, checks []check.Required) string {
	for _, r := range s.cfg.Required {
		if r.Repo != k.Repo || !RefMatches(r.Ref, k.Ref) {
			continue
		}
		for _, name := range r.Checks {
			if !slices.ContainsFunc(checks, func(c check.Required) bool { return c.Name == name }) {
				return name
			}
		}
	}
	return ""
}

// waived returns the end of the waiver of the check name for a land onto k, if a waiver covers it now.
func (s *Service) waived(k Key, name string) (time.Time, bool) {
	now := s.clock.Now()
	for _, w := range s.cfg.Waivers {
		if w.Repo == k.Repo && RefMatches(w.Ref, k.Ref) && w.Until.After(now) && slices.Contains(w.Checks, name) {
			return w.Until, true
		}
	}
	return time.Time{}, false
}

// initialState is the state that a land shows for a check before its first verdict, so a waiver shows from the start.
func (s *Service) initialState(k Key, name string) CheckState {
	if until, ok := s.waived(k, name); ok {
		return CheckState{Name: name, State: check.Waived, Until: until.UTC().Format(time.RFC3339)}
	}
	return CheckState{Name: name, State: check.Pending}
}

func (s *Service) egressRefused(repo string, checks []check.Required) *Error {
	r, _ := s.checks.Runner(repo)
	for _, c := range checks {
		if c.Egress && !slices.Contains(r.EgressChecks, c.Name) {
			return &Error{Code: CodeInvalid, Message: fmt.Sprintf("check %q needs egress, which the runner entry of the repository does not allow", c.Name)}
		}
	}
	return nil
}

// Request names the branch to land and where.
type Request struct {
	// ID is chosen by the caller. A repeat of an accepted ID answers the land that it made. Empty means ward chooses one.
	ID           string
	Repo         string
	Ref          string
	Branch       string
	Base         string
	Head         string
	DeleteBranch bool
	// Actor made the request. A repeat of an ID keeps the actor of the first request.
	Actor meta.Actor
	// Owner is the key, or the person without one, that the limit of open lands counts for.
	Owner string
	// Reserved says that the token of the request has the scope land:reserved. A repeat of an ID keeps the first value.
	Reserved bool
}

// Service accepts lands and runs the queue of each (repo, ref).
type Service struct {
	cfg    Config
	store  Store
	checks *check.Manager
	clock  check.Clock
	log    *slog.Logger

	driver workflow.Handle

	grants *mottegrant.Cache

	mu  sync.Mutex
	ctx context.Context
	// queued holds the time that each land of this process was accepted, for the span of its run.
	queued sync.Map
}

// waited returns the span attribute of the longest time that a land of ls has waited in this process, or none.
func (s *Service) waited(ls ...Land) []attribute.KeyValue {
	var longest time.Duration
	for _, l := range ls {
		if at, ok := s.queued.LoadAndDelete(l.ID); ok {
			longest = max(longest, s.clock.Now().Sub(at.(time.Time)))
		}
	}
	if longest == 0 {
		return nil
	}
	return []attribute.KeyValue{attribute.Float64("queue_wait_ms", float64(longest)/1e6)}
}

// New returns a service. A nil clock means the wall clock.
func New(cfg Config, store Store, checks *check.Manager, clock check.Clock, log *slog.Logger, drive workflow.Factory) *Service {
	if clock == nil {
		clock = check.RealClock()
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	now, waivers := clock.Now(), cfg.Waivers
	cfg.Waivers = nil
	for _, w := range waivers {
		if w.Until.After(now) {
			cfg.Waivers = append(cfg.Waivers, w)
			continue
		}
		log.Warn("waiver ended, so ward ignores it", "repo", w.Repo, "ref", w.Ref, "checks", w.Checks, "until", w.Until.Format(time.RFC3339))
	}
	s := &Service{cfg: cfg, store: store, checks: checks, clock: clock, log: log, grants: &mottegrant.Cache{Signer: mottegrant.Signer{Kid: cfg.Kid, Key: cfg.Key}}}
	s.driver = drive(workflow.Bound{Step: s.run, Pending: s.pending, Clock: clock})
	if checks != nil {
		checks.OnResult(s.onResult)
	}
	return s
}

// Start resumes every land that has not ended. The queues stop when ctx ends.
func (s *Service) Start(ctx context.Context) error {
	s.mu.Lock()
	s.ctx = ctx
	s.mu.Unlock()
	return s.driver.Start(ctx)
}

// Wait returns when every queue has stopped. Call it after the context of Start ends.
func (s *Service) Wait() { s.driver.Wait() }

func (s *Service) pending(ctx context.Context) ([]workflow.Key, error) {
	keys, err := s.store.UnfinishedKeys(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]workflow.Key, len(keys))
	for i, k := range keys {
		out[i] = queueKey(k)
	}
	return out, nil
}

func (s *Service) onResult(repo string) {
	s.kickAll("a check result", func(k Key) bool { return k.Repo == repo })
}

// KeyRevoked wakes every queue, so that the lands of the revoked key end now and not when their queue runs next.
func (s *Service) KeyRevoked() { s.kickAll("a revoked key", func(Key) bool { return true }) }

func (s *Service) kickAll(why string, match func(Key) bool) {
	keys, err := s.store.UnfinishedKeys(s.startCtx())
	if err != nil {
		s.log.Error("find the land queues", "for", why, "error", err.Error())
		return
	}
	for _, k := range keys {
		if !match(k) {
			continue
		}
		if err := s.kick(k); err != nil {
			s.log.Error("signal a land queue", "repo", k.Repo, "ref", k.Ref, "error", err.Error())
		}
	}
}

// ErrIDInUse means that the ID of a request belongs to a land of another repository, ref or branch.
var ErrIDInUse = errors.New("land: the id belongs to another land")

// ErrTooManyOpen means that the owner of a request has as many open lands as the limit allows.
var ErrTooManyOpen = errors.New("land: too many open lands")

// ValidRef applies the rule of motte for the name of a stored ref, and refuses each control character.
func ValidRef(name string) bool {
	if len(name) > 255 || name == "@" || !utf8.ValidString(name) || strings.HasSuffix(name, ".") || strings.Contains(name, "..") ||
		strings.Contains(name, "@{") || strings.ContainsAny(name, " ~^:?*[\\") || strings.ContainsFunc(name, unicode.IsControl) {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

// ValidBranch reports whether a land may take its change from the stored ref name, and delete it. motte stores a branch by
// its plain name. A name under refs/ is a tag or a ref that motte or ward keeps for itself.
func ValidBranch(name string) bool { return ValidRef(name) && !strings.HasPrefix(name, "refs/") }

// RefAllowed reports whether a pattern of the configuration names ref.
func (s *Service) RefAllowed(ref string) bool {
	refs := s.cfg.Refs
	if refs == nil {
		refs = []string{"main"}
	}
	for _, p := range refs {
		if RefMatches(p, ref) {
			return true
		}
	}
	return false
}

// Enqueue records a land in state queued and wakes the queue of its ref. A repeat of a request ID answers the land that the
// first request made, and ErrIDInUse answers a request that differs from it.
func (s *Service) Enqueue(ctx context.Context, req Request) (Land, error) {
	id := req.ID
	if id == "" {
		var b [16]byte
		if _, err := rand.Read(b[:]); err != nil {
			return Land{}, err
		}
		id = hex.EncodeToString(b[:])
	} else if l, ok, err := s.Repeat(ctx, req); ok || err != nil {
		if err != nil {
			return l, err
		}
		return s.Resignal(l)
	}
	if err := s.refuse(ctx, req); err != nil {
		return Land{}, err
	}
	l := Land{ID: id, Repo: req.Repo, Ref: req.Ref, Branch: req.Branch, Base: req.Base, Head: req.Head, DeleteBranch: req.DeleteBranch, State: Queued, Checks: []CheckState{}, Actor: req.Actor, Owner: req.Owner, Reserved: req.Reserved, CreatedAt: s.clock.Now().UTC()}
	ctx, end := span(ctx, "ward.land.enqueue", attribute.String("land_id", l.ID))
	s.queued.Store(l.ID, s.clock.Now())
	err := s.store.InsertLand(ctx, l, cmp.Or(s.cfg.MaxOpen, DefaultMaxOpen))
	end(err)
	if err != nil {
		s.queued.Delete(l.ID)
		if req.ID != "" {
			if again, ok, rerr := s.Repeat(ctx, req); ok || rerr != nil {
				if rerr != nil {
					return again, rerr
				}
				return s.Resignal(again)
			}
		}
		return Land{}, err
	}
	if err := s.kick(Key{req.Repo, req.Ref}); err != nil {
		return Land{}, err
	}
	return l, nil
}

func (s *Service) Resignal(l Land) (Land, error) {
	if l.State.Ended() {
		return l, nil
	}
	if err := s.kick(Key{l.Repo, l.Ref}); err != nil {
		return Land{}, err
	}
	return l, nil
}

// ErrRefused means that motte cannot land the change of a request on its own: the range is too large for one land, holds a
// merge commit, or does not reach the base.
var ErrRefused = errors.New("land: the change cannot land")

// refuse asks motte for a trial land of the change alone, on the tip, and returns ErrRefused when motte refuses the change
// itself. A conflict is not a refusal, because the ref moves. A failed read or trial refuses nothing: the train decides.
func (s *Service) refuse(ctx context.Context, req Request) error {
	reader, merger := s.client(grant.ScopeRead, req.Repo), s.client(grant.ScopeMerge, req.Repo, req.Ref)
	if req.Base == "" {
		return nil
	}
	tip, err := reader.Ref(ctx, req.Ref)
	if err != nil {
		return nil
	}
	branch, err := reader.Ref(ctx, req.Branch)
	if err != nil {
		return nil
	}
	res, err := merger.LandTrial(ctx, req.Repo, api.TrialRequest{Tip: tip.Commit, Changes: []api.TrialChange{{Head: branch.Commit, Base: req.Base}}})
	if err != nil || len(res.Items) != 1 || res.Items[0].Error == nil || !refusedCode(res.Items[0].Error.Code) {
		return nil
	}
	return ErrRefused
}

// Repeat returns the land that req.ID made when it exists and agrees with req.
func (s *Service) Repeat(ctx context.Context, req Request) (Land, bool, error) {
	l, ok, err := s.store.Land(ctx, req.ID)
	switch {
	case err != nil || !ok:
		return Land{}, false, err
	case req.Actor.Class == meta.KeyServer && !l.StartedBy(req.Actor.Device), l.Repo != req.Repo || l.Ref != req.Ref || l.Branch != req.Branch || req.Base != "" && l.Base != req.Base || req.Head != "" && l.Head != req.Head || l.DeleteBranch != req.DeleteBranch:
		return Land{}, true, ErrIDInUse
	}
	return l, true, nil
}

// Cancel stops a land that has not ended and wakes its queue, which ends it. A land in the state landing can still land,
// because motte may have done its final call.
func (s *Service) Cancel(ctx context.Context, id string, by meta.Actor) (Land, bool, error) {
	l, ok, err := s.store.CancelLand(ctx, id, by)
	if err != nil || !ok {
		return l, ok, err
	}
	l, err = s.Resignal(l)
	return l, true, err
}

func (s *Service) List(ctx context.Context, f ListFilter, before int64, n int) ([]Listed, error) {
	return s.store.ListLands(ctx, f, before, n)
}

// Before returns the number of lands that the queue of l takes before l.
func (s *Service) Before(ctx context.Context, l Land) (int, error) {
	return s.store.LandsBefore(ctx, l.ID)
}

// Get returns a land. The baseline state is known, or the state of the land now when known is empty. With a positive wait,
// Get returns when the state differs from the baseline, or when the wait ends. It reads the store again every
// check.PollEvery on the injected clock, so the answer does not depend on which process made the change.
func (s *Service) Get(ctx context.Context, id string, wait time.Duration, known State) (Land, bool, error) {
	first, ok, err := s.store.Land(ctx, id)
	if err != nil || !ok {
		return first, ok, err
	}
	if known == "" {
		known = first.State
	}
	if wait <= 0 || first.State != known || first.State.Ended() {
		return first, true, nil
	}
	end := s.clock.Now().Add(min(wait, MaxWait))
	for {
		remaining := end.Sub(s.clock.Now())
		if remaining <= 0 {
			return s.reread(ctx, id)
		}
		select {
		case <-s.clock.After(min(check.PollEvery, remaining)):
		case <-s.done():
			return s.reread(ctx, id)
		case <-ctx.Done():
			return first, true, ctx.Err()
		}
		cur, ok, err := s.store.Land(ctx, id)
		if err != nil || !ok || cur.State != known {
			return cur, ok, err
		}
	}
}

func (s *Service) done() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ctx.Done()
}

func (s *Service) startCtx() context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ctx
}

func (s *Service) reread(ctx context.Context, id string) (Land, bool, error) {
	return s.store.Land(ctx, id)
}

func queueKey(k Key) workflow.Key { return workflow.Key("land:" + k.Repo + ":" + k.Ref) }

func parseKey(wk workflow.Key) Key {
	rest := strings.TrimPrefix(string(wk), "land:")
	i := strings.LastIndex(rest, ":")
	return Key{rest[:i], rest[i+1:]}
}

func (s *Service) kick(k Key) error { return s.driver.Signal(s.startCtx(), queueKey(k)) }

var errWait = errors.New("land: wait for a check result")

const waitGuard = time.Minute

func (s *Service) run(ctx context.Context, wk workflow.Key) (workflow.Next, error) {
	k := parseKey(wk)
	ls, err := s.store.NextLands(ctx, k, trainMax)
	if err != nil && ctx.Err() == nil {
		s.log.Error("read the land queue", "repo", k.Repo, "ref", k.Ref, "error", err.Error())
	}
	if err != nil || len(ls) == 0 {
		return workflow.Next{}, err
	}
	switch ended, err := s.endStopped(ctx, k, ls); {
	case err != nil:
		if ctx.Err() == nil {
			s.log.Error("end the stopped lands", "repo", k.Repo, "ref", k.Ref, "error", err.Error())
		}
		return workflow.Next{}, err
	case ended:
		return workflow.Next{At: s.clock.Now()}, nil
	}
	if c := ls[0].Call; ls[0].State == Landing && c != nil && c.NotBefore.After(s.clock.Now()) {
		return workflow.Next{At: c.NotBefore}, nil
	}
	if ls[0].State == Checking {
		n := 1
		for n < len(ls) && ls[n].State == Checking {
			n++
		}
		ls = ls[:n]
	}
	switch err = s.step(ctx, k, ls); {
	case errors.Is(err, errWait):
		return workflow.Next{At: s.clock.Now().Add(waitGuard)}, nil
	case errors.Is(err, ErrStopped):
		return workflow.Next{At: s.clock.Now()}, nil
	case err != nil:
		if ctx.Err() == nil {
			s.log.Error("record the land", "land", ls[0].ID, "error", err.Error())
		}
		return workflow.Next{}, err
	}
	return workflow.Next{At: s.clock.Now()}, nil
}

var stopText = map[wardapi.Code]string{
	CodeCanceled:   "an operator canceled the land",
	CodeKeyRevoked: "the key that made the land is revoked",
}

// endStopped fails the stopped lands of k. ls holds its oldest lands. A checking land after a stopped one was tried on the
// result of it, so it goes back to the queue in the same transaction.
func (s *Service) endStopped(ctx context.Context, k Key, ls []Land) (bool, error) {
	stopped, err := s.store.StoppedLands(ctx, k)
	if err != nil || len(stopped) == 0 {
		return false, err
	}
	cs, ids := make([]change, len(stopped)), map[string]bool{}
	for i := range stopped {
		l := &stopped[i].Land
		l.Error = &Error{Code: stopped[i].Code, Message: stopText[stopped[i].Code]}
		cs[i], ids[l.ID] = change{l, Failed}, true
		s.queued.Delete(l.ID)
	}
	if first := slices.IndexFunc(ls, func(l Land) bool { return ids[l.ID] }); first >= 0 {
		rest := slices.DeleteFunc(checking(ls[first:]), func(l *Land) bool { return ids[l.ID] })
		cs = append(cs, queued(rest)...)
	}
	return true, s.saveAll(ctx, cs...)
}

// step runs the oldest lands of k, as far as one pass takes them: the stored call of a land in the state landing, else one
// train.
func (s *Service) step(ctx context.Context, k Key, ls []Land) error {
	if ls[0].State == Landing && ls[0].Call != nil {
		ctx, end := span(ctx, "ward.land.resume", append(s.waited(ls[0]), attribute.String("land_id", ls[0].ID))...)
		err := s.conclude(ctx, &ls[0], s.send(ctx, &ls[0]), checking(ls[1:])...)
		end(err)
		return err
	}
	if ls[0].State == Checking && !slices.ContainsFunc(ls, func(l Land) bool { return l.Trial == nil }) {
		ctx, end := span(ctx, "ward.land.resume_train", append(s.waited(ls...), attribute.Int("size", len(ls)), attribute.String("land_id", ls[0].ID))...)
		err := s.resume(ctx, k, ls)
		end(err)
		return err
	}
	ctx, end := span(ctx, "ward.land.train", append(s.waited(ls...), attribute.Int("size", len(ls)), attribute.String("land_id", ls[0].ID))...)
	err := s.runTrain(ctx, k, ls)
	end(err)
	return err
}

// client returns a client of motte. A grant expires on the wall clock of motte, so grants ignore the injected clock. The merge client sets no budget, because a budget also replaces the land limit.
func (s *Service) client(scope grant.Scope, repo string, refs ...string) *client.Client {
	var opts []client.Option
	if scope == grant.ScopeRead || scope == grant.ScopeImport {
		opts = append(opts, client.WithBudget(cmp.Or(s.cfg.ReadBudget, DefaultReadBudget)))
	}
	return client.New(s.cfg.URL, s.grants.Source(scope, repo, "ward", refs...), opts...)
}

// merger returns a client that moves ref for the land l. Its grant names the actor of l, so motte records who landed.
func (s *Service) merger(l *Land, ref string) *client.Client {
	var by *grant.OnBehalf
	if a := l.Actor; a.Principal != "" {
		by = &grant.OnBehalf{Principal: a.Principal, Device: a.Device, Agent: a.Agent, Label: a.Label}
	}
	return client.New(s.cfg.URL, s.grants.MergeSource(l.Repo, "ward", by, ref))
}

func checking(ls []Land) []*Land {
	var out []*Land
	for i := range ls {
		if ls[i].State == Checking {
			out = append(out, &ls[i])
		}
	}
	return out
}
