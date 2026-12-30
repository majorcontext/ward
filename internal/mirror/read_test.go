package mirror_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.majorcontext.com/motte/api"
	"go.majorcontext.com/motte/grant"
	"go.majorcontext.com/motte/signing"

	"go.majorcontext.com/ward/internal/gitremote"
	"go.majorcontext.com/ward/internal/mirror"
	"go.majorcontext.com/ward/internal/state/memory"
	"go.majorcontext.com/ward/internal/syncer/fakesyncer"
	"go.majorcontext.com/ward/internal/workflow"
	"go.majorcontext.com/ward/internal/workflow/manual"
)

// fakeMotte answers the reads of the mirror from one event log. A read examines two events, whatever their repository. It has
// no lock, because the manual driver runs one step at a time.
type fakeMotte struct {
	URL    string
	log    []api.Event
	floor  int
	refs   map[string]map[string]string
	scopes map[grant.Scope]bool
	// busy answers the event reads of a repository with 429 and this Retry-After. onRead runs before each answer to a read of
	// the events, and onRefs before the refs are read.
	busy   map[string]string
	onRead func(repo string, latest bool)
	subs   int
	onRefs func()
	onRef  func()
}

func (m *fakeMotte) handle(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ".")
	raw, _ := base64.RawURLEncoding.DecodeString(parts[len(parts)-2])
	var c grant.Claims
	_ = json.Unmarshal(raw, &c)
	q := r.URL.Query()
	m.scopes[c.Scope] = true
	switch {
	case r.URL.Path == "/v1/events" && m.onRead != nil:
		m.onRead(c.Repo, q.Get("from") == "latest")
	case r.URL.Path == "/v1/vcs/refs" && m.onRefs != nil:
		m.onRefs()
	case strings.HasPrefix(r.URL.Path, "/v1/vcs/refs/") && m.onRef != nil:
		m.onRef()
	}
	if after, busy := m.busy[c.Repo]; busy && r.URL.Path == "/v1/events" {
		w.Header().Set("Retry-After", after)
		http.Error(w, `{"error":{"code":"vcs_busy","message":"no"}}`, http.StatusTooManyRequests)
		return
	}
	name, one := strings.CutPrefix(r.URL.Path, "/v1/vcs/refs/")
	switch {
	case r.URL.Path == "/v1/subscriptions" && r.Method == http.MethodPost:
		m.subs++
		_ = json.NewEncoder(w).Encode(api.Subscription{ID: "new", Cursor: strconv.Itoa(len(m.log))})
	case r.URL.Path == "/v1/subscriptions":
		_, _ = w.Write([]byte(`{"subscriptions":[]}`))
	case r.URL.Path == "/v1/events":
		out := api.Events{Events: []api.Event{}, Cursor: strconv.Itoa(len(m.log))}
		if q.Get("from") == "" {
			at, _ := strconv.Atoi(q.Get("cursor"))
			if at < m.floor {
				http.Error(w, `{"error":{"code":"vcs_events_pruned","message":"no"}}`, http.StatusGone)
				return
			}
			if at > len(m.log) {
				http.Error(w, `{"error":{"code":"invalid_body","message":"no"}}`, http.StatusBadRequest)
				return
			}
			end := min(at+2, len(m.log))
			for _, ev := range m.log[at:end] {
				if ev.Repo == c.Repo {
					out.Events = append(out.Events, ev)
				}
			}
			out.Cursor = strconv.Itoa(end)
		}
		_ = json.NewEncoder(w).Encode(out)
	case one && m.refs[c.Repo][name] == "":
		http.Error(w, `{"error":{"code":"vcs_not_found","message":"not found"}}`, http.StatusNotFound)
	case one:
		_ = json.NewEncoder(w).Encode(api.Ref{Name: name, Commit: m.refs[c.Repo][name]})
	default:
		refs := []api.Ref{}
		for n, commit := range m.refs[c.Repo] {
			refs = append(refs, api.Ref{Name: n, Commit: commit})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"refs": refs})
	}
}

// rig runs an engine on a memory store, a fake motte and fake remotes. It has a mirror a of the repository native:a, and so on.
type rig struct {
	t     *testing.T
	motte *fakeMotte
	world *fakesyncer.World
	store *faultStore
	d     *manual.Driver
	from  mirror.EventSource
	e     *mirror.Engine
}

// faultStore fails the writes of a read when left is 0, as a process that ends there. A negative left never gets there.
type faultStore struct {
	*memory.Store
	left int
	// onStats runs after each read of the stats.
	onStats func()
}

func (s *faultStore) Stats(ctx context.Context) ([]mirror.Stats, error) {
	out, err := s.Store.Stats(ctx)
	if s.onStats != nil {
		s.onStats()
	}
	return out, err
}

func (s *faultStore) RecordRead(ctx context.Context, repo, from, to string) (bool, error) {
	if s.left == 0 {
		return false, errors.New("the process ends here")
	}
	s.left--
	return s.Store.RecordRead(ctx, repo, from, to)
}

func (s *faultStore) Triggers(ctx context.Context, name string, events []api.Event, now time.Time) error {
	if s.left == 0 {
		return errors.New("the process ends here")
	}
	s.left--
	return s.Store.Triggers(ctx, name, events, now)
}

// rigClock is the clock of the manual driver. The driver keeps the time across a restart of the engine.
type rigClock struct{ r *rig }

func (c rigClock) Now() time.Time { return c.r.d.Now() }

func (rigClock) After(time.Duration) <-chan time.Time { return nil }

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{t: t, from: mirror.EventsPoll, d: manual.New(manual.Config{Start: time.Unix(1_000_000, 0)}), world: fakesyncer.NewWorld(), store: &faultStore{Store: memory.New(), left: -1},
		motte: &fakeMotte{refs: map[string]map[string]string{}, scopes: map[grant.Scope]bool{}, busy: map[string]string{}}}
	srv := httptest.NewServer(http.HandlerFunc(r.motte.handle))
	// The Close of srv itself closes the idle connections of every parallel test, and that fails their calls.
	t.Cleanup(func() { _ = srv.Config.Close() })
	r.motte.URL = srv.URL
	return r
}

func (r *rig) start(names ...string) {
	r.t.Helper()
	r.load(names...)
	r.d.Settle()
}

// load starts a new engine on the state and runs no step, with a mirror for each name. The first letter of a name is its
// repository.
func (r *rig) load(names ...string) {
	r.t.Helper()
	key, err := signing.Generate()
	secret := filepath.Join(r.t.TempDir(), "secret")
	if err := errors.Join(err, os.WriteFile(secret, []byte("s"), 0o600)); err != nil {
		r.t.Fatal(err)
	}
	cfg := mirror.Config{DataDir: r.t.TempDir(), Motte: mirror.MotteConfig{URL: r.motte.URL, Kid: "k", Key: key}, Events: r.from}
	for _, n := range names {
		cfg.Mirrors = append(cfg.Mirrors, mirror.Entry{Name: n, Repo: "native:" + n[:1], Remote: "https://remote.invalid/" + n, Refs: []string{"*"}, Username: "u", CredentialFile: secret})
	}
	r.e = mirror.New(cfg, r.store, mirror.Options{Clock: rigClock{r}, Remote: r.world.Remote, Syncer: fakesyncer.New(r.world),
		Logger: slog.New(slog.NewTextHandler(r.t.Output(), nil)), Drive: func(b workflow.Bound) workflow.Handle {
			r.d = manual.New(manual.Config{Step: b.Step, Pending: b.Pending, Start: rigClock{r}.Now()})
			return r.d
		}})
	if err := r.e.Start(r.t.Context()); err != nil {
		r.t.Fatal(err)
	}
}

// round passes the time of one read of every repository.
func (r *rig) round() {
	for range 12 {
		r.d.Advance(time.Second)
	}
}

// change moves a ref of a repository in motte and returns its commit.
func (r *rig) change(repo, ref string) string {
	c := r.world.Commit()
	r.world.Publish(r.motte.URL+"/git/native/"+repo+".git", "refs/heads/"+ref, c)
	if r.motte.refs["native:"+repo] == nil {
		r.motte.refs["native:"+repo] = map[string]string{}
	}
	r.motte.refs["native:"+repo][ref] = c
	r.motte.log = append(r.motte.log, api.Event{Repo: "native:" + repo, Ref: ref, New: c, Partition: 1, Seq: int64(len(r.motte.log) + 1)})
	return c
}

func (r *rig) remote(name, ref string) string {
	refs, _ := r.world.Remote.List(r.t.Context(), "https://remote.invalid/"+name, gitremote.Cred{})
	return refs["refs/heads/"+ref]
}

func (r *rig) want(name, ref, commit string) {
	r.t.Helper()
	if got := r.remote(name, ref); got != commit {
		r.t.Fatalf("remote of %s: %s = %q, want %q", name, ref, got, commit)
	}
}

func (r *rig) cursor(repo string) string {
	c, err := r.store.ReadCursor(r.t.Context(), "native:"+repo)
	if err != nil {
		r.t.Fatal(err)
	}
	return c
}

// gauge returns a metric, or -1 when it is missing.
func (r *rig) gauge(name string) float64 {
	r.t.Helper()
	families, err := r.e.Registry().Gather()
	if err != nil {
		r.t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() == name && len(f.GetMetric()) == 1 {
			return f.GetMetric()[0].GetGauge().GetValue()
		}
	}
	return -1
}

func TestPollReadsPastEmptyPagesOfOtherRepositoriesWithAReadGrantAlone(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	before, lists := r.change("a", "old"), 0
	r.motte.onRefs = func() { lists++ }
	r.start("a", "a-second", "b")
	r.round()
	if lists != 3 {
		t.Errorf("%d reconciles at the first start, want one for each mirror", lists)
	}
	r.want("a", "old", before)
	r.want("a-second", "old", before)
	for range 5 {
		r.change("b", "main")
	}
	c, reads := r.change("a", "main"), 0
	r.motte.onRead = func(repo string, _ bool) {
		if repo == "native:a" {
			reads++
		}
	}
	r.d.Advance(12 * time.Second)
	r.want("a", "main", c)
	r.want("a-second", "main", c)
	if reads != 4 {
		t.Errorf("two mirrors of one repository read it %d times, want 3 pages and one at the head", reads)
	}
	if len(r.motte.scopes) != 1 || !r.motte.scopes[grant.ScopeRead] {
		t.Errorf("scopes at motte = %v, want read alone", r.motte.scopes)
	}
}

func TestPollRepeatsAPageWhenWardStopsBetweenTheTriggersAndTheCursor(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.start("a")
	r.round()
	at, c := r.cursor("a"), r.change("a", "main")
	r.store.left = 1
	r.round()
	r.store.left = -1
	r.start("a")
	r.round()
	if r.want("a", "main", c); r.cursor("a") == at {
		t.Error("the page was not read to its end")
	}
}

func TestPollKeepsReadingWhileARemoteFailsAndPushesWhenItReturns(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.start("a", "b")
	r.round()
	r.world.Remote.Fail("https://remote.invalid/a", gitremote.KindAuth)
	first := r.change("a", "one")
	r.round()
	at := r.cursor("a")
	second, other := r.change("a", "two"), r.change("b", "main")
	r.round()
	r.want("a", "one", "")
	r.want("b", "main", other)
	if r.cursor("a") == at {
		t.Error("a failing remote stopped the position")
	}
	if age := r.gauge("ward_mirror_change_age_seconds"); age < 12 || age > 24 {
		t.Errorf("age of the oldest change = %v, want that of the first", age)
	}
	r.world.Remote.Recover("https://remote.invalid/a")
	r.d.Advance(6 * time.Minute)
	r.want("a", "one", first)
	r.want("a", "two", second)
	if age := r.gauge("ward_mirror_change_age_seconds"); age != 0 {
		t.Errorf("age with no open change = %v, want 0", age)
	}
}

func TestPushesGoOnWhileARepositoryWaitsForItsFirstCursor(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.start("a", "b")
	r.round()
	r.world.Remote.Fail("https://remote.invalid/a", gitremote.KindAuth)
	r.world.Remote.Fail("https://remote.invalid/b", gitremote.KindAuth)
	a, b := r.change("a", "main"), r.change("b", "main")
	r.round()
	if err := r.e.RequestReset(t.Context()); err != nil {
		t.Fatal(err)
	}
	held := ""
	r.motte.onRead = func(repo string, latest bool) {
		if !latest || held != "" {
			return
		}
		held = strings.TrimPrefix(repo, "native:")
		r.world.Remote.Recover("https://remote.invalid/a")
		r.world.Remote.Recover("https://remote.invalid/b")
		r.d.Advance(6 * time.Minute)
		if r.remote("a", "main") != a || r.remote("b", "main") != b || r.cursor(held) != "" {
			t.Errorf("remotes %q and %q, cursor %q of %s, want both pushes and no cursor", r.remote("a", "main"), r.remote("b", "main"), r.cursor(held), held)
		}
	}
	if r.round(); held == "" {
		t.Error("no repository asked for a new cursor")
	}
}

func TestPollTakesANewCursorForTheOneRepositoryThatMotteRefuses(t *testing.T) {
	t.Parallel()
	for name, lose := range map[string]func(*fakeMotte){
		"events are pruned":  func(m *fakeMotte) { m.floor = len(m.log) },
		"motte lost its log": func(m *fakeMotte) { m.log = nil },
	} {
		r := newRig(t)
		r.change("b", "old")
		r.start("a", "b")
		r.round()
		c, lists := r.change("a", "main"), 0
		lose(r.motte)
		r.motte.busy["native:b"] = ""
		r.motte.onRefs = func() { lists++ }
		r.round()
		r.want("a", "main", c)
		if lists != 1 || r.cursor("b") == "" {
			t.Errorf("%s: %d reconciles and cursor %q of b, want a change of the one repository", name, lists, r.cursor("b"))
		}
	}
}

func TestPollWaitsAsLongAsMotteAsksButNoLongerThanFiveMinutes(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.start("a", "b")
	r.round()
	r.motte.busy["native:a"] = "120"
	r.round()
	c, other := r.change("a", "main"), r.change("b", "main")
	delete(r.motte.busy, "native:a")
	r.d.Advance(100 * time.Second)
	r.want("a", "main", "")
	r.want("b", "main", other)
	if age := r.gauge("ward_mirror_read_age_seconds"); age < 100 {
		t.Errorf("read age = %v, want that of the repository that waits", age)
	}
	r.d.Advance(20 * time.Second)
	r.want("a", "main", c)
	r.motte.busy["native:a"] = r.d.Now().Add(132 * time.Second).UTC().Format(http.TimeFormat)
	r.round()
	c = r.change("a", "main")
	delete(r.motte.busy, "native:a")
	r.d.Advance(100 * time.Second)
	if r.remote("a", "main") == c {
		t.Error("ward read before the date of motte")
	}
	r.d.Advance(20 * time.Second)
	r.want("a", "main", c)
	for _, seconds := range []string{"86400", "4294967296", "184467440737095516160"} {
		var reads []time.Time
		r.motte.onRead = func(repo string, _ bool) {
			if repo == "native:a" {
				reads = append(reads, r.d.Now())
			}
		}
		r.motte.busy["native:a"] = seconds
		r.round()
		if len(reads) != 1 {
			t.Fatalf("Retry-After %s: want one refusal, got %v", seconds, reads)
		}
		c = r.change("a", "main")
		delete(r.motte.busy, "native:a")
		r.d.Advance(reads[0].Add(5*time.Minute).Sub(r.d.Now()) - time.Nanosecond)
		if len(reads) != 1 {
			t.Fatalf("Retry-After %s: early read at %v", seconds, reads)
		}
		r.d.Advance(time.Nanosecond)
		r.want("a", "main", c)
	}
}

func TestAReconcileThatBeganBeforeTheNewCursorDoesNotEndTheRequestOfTheCursor(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.start("a")
	lists := 0
	r.round()
	r.motte.onRefs = func() {
		if lists++; lists == 1 {
			_ = r.store.StartRead(t.Context(), "native:a", "0", []string{"a"}, r.d.Now())
		}
	}
	_, _ = r.e.RequestReconcile(t.Context(), "a")
	if r.d.Settle(); lists != 2 {
		t.Fatalf("%d reconciles, want one more after the cursor", lists)
	}
}

func TestPollAgesGrowUntilAReadAndAReconcileSucceedAndForgetARemovedMirror(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.motte.busy["native:b"] = ""
	r.world.Remote.Fail("https://remote.invalid/b", gitremote.KindAuth)
	r.start("a", "b")
	r.d.Advance(30 * time.Minute)
	for _, name := range []string{"ward_mirror_read_age_seconds", "ward_mirror_change_age_seconds"} {
		if age := r.gauge(name); age != 1800 {
			t.Errorf("%s = %v, want the time since the start", name, age)
		}
	}
	r.start("a")
	r.round()
	if read, change := r.gauge("ward_mirror_read_age_seconds"), r.gauge("ward_mirror_change_age_seconds"); read > 12 || change != 0 {
		t.Errorf("ages without the failing mirror = %v and %v", read, change)
	}
}

func TestASlowReadHoldsUpNoOtherRepositoryAndNoPush(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	a, b := r.change("a", "main"), r.change("b", "main")
	r.start("a", "b")
	slow := false
	r.motte.onRead = func(repo string, latest bool) {
		if repo != "native:a" || latest || slow {
			return
		}
		slow = true
		r.d.Settle()
		if r.remote("a", "main") != a || r.remote("b", "main") != b {
			t.Error("the read of a held up a push")
		}
	}
	if r.d.Advance(10 * time.Second); !slow {
		t.Error("a was not read")
	}
}

func TestStartWithPollRunsNoStoredWorkOfTheSubscription(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{mirror.WantCatchUp, mirror.WantReset} {
		r := newRig(t)
		r.motte.floor = 1
		r.change("a", "main")
		ctx, now := t.Context(), r.d.Now()
		if err := errors.Join(r.store.SetSubscription(ctx, "old", "0", false), r.store.RequestWant(ctx, mirror.ServiceScope, kind, "", 0, now)); err != nil {
			t.Fatal(err)
		}
		r.start("a")
		r.round()
		svc, err := r.store.Service(ctx)
		if err != nil || svc.Events != mirror.EventsPoll || r.motte.subs != 0 || r.motte.scopes[grant.ScopeOperator] {
			t.Errorf("%s: source %q, %d new subscriptions, scopes %v, %v; want poll and no operator", kind, svc.Events, r.motte.subs, r.motte.scopes, err)
		}
	}
}

func TestStartWithASubscriptionDoesTheStoredResetOfPollOnce(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.start("a")
	r.round()
	if err := r.store.RequestWant(t.Context(), mirror.ServiceScope, mirror.WantReset, "", 0, r.d.Now()); err != nil {
		t.Fatal(err)
	}
	r.from = mirror.EventsSubscription
	r.start("a")
	if svc, err := r.store.Service(t.Context()); err != nil || svc.Events != mirror.EventsSubscription || r.motte.subs != 1 {
		t.Errorf("source %q, %d subscriptions made, %v; want one", svc.Events, r.motte.subs, err)
	}
}

func TestAChangeKeepsItsAgeWhenTheReconcileSucceedsAndThePushFails(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	c := r.change("a", "main")
	r.world.Remote.Fail("https://remote.invalid/a", gitremote.KindAuth)
	r.start("a")
	r.d.Advance(30 * time.Minute)
	r.world.Remote.Recover("https://remote.invalid/a")
	r.motte.onRefs = func() { r.motte.onRef = func() { r.world.Remote.Fail("https://remote.invalid/a", gitremote.KindAuth) } }
	r.d.Advance(6 * time.Minute)
	if known, _ := r.store.HasMirror(t.Context(), "a"); !known {
		t.Fatal("the reconcile did not end")
	}
	r.want("a", "main", "")
	if age := r.gauge("ward_mirror_change_age_seconds"); age < 1800 {
		t.Errorf("age = %v after the listing, want that of the first request", age)
	}
	r.motte.onRef, r.motte.onRefs = nil, nil
	r.world.Remote.Recover("https://remote.invalid/a")
	r.d.Advance(6 * time.Minute)
	r.want("a", "main", c)
	if age := r.gauge("ward_mirror_change_age_seconds"); age != 0 {
		t.Errorf("age after the push = %v", age)
	}
}

func TestAChangeOfTheSourceShowsAnOpenChangeUntilEachRepositoryWasRead(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	for _, name := range []string{"a", "b"} {
		if err := r.store.Reconciled(t.Context(), name, nil, r.d.Now(), 0, 0); err != nil {
			t.Fatal(err)
		}
		r.motte.busy["native:"+name] = ""
	}
	r.load("a", "b")
	if ws, err := r.store.Wants(t.Context()); err != nil || len(ws) != 3 {
		t.Fatalf("wants before the first step = %+v, %v; want init and two reconciles", ws, err)
	}
	for range 60 {
		r.d.Advance(time.Minute)
		if age := r.gauge("ward_mirror_change_age_seconds"); age == 0 {
			t.Fatal("the sign of success shows while motte refuses every read")
		}
	}
	delete(r.motte.busy, "native:a")
	r.d.Advance(2 * time.Minute)
	if age := r.gauge("ward_mirror_change_age_seconds"); age == 0 {
		t.Fatal("the sign of success shows while motte refuses the reads of one repository")
	}
	delete(r.motte.busy, "native:b")
	r.d.Advance(2 * time.Minute)
	if age := r.gauge("ward_mirror_change_age_seconds"); age != 0 {
		t.Errorf("age = %v after every repository was read and reconciled", age)
	}
}

func TestTheSignOfSuccessStaysAwayWhenAReconcileEndsDuringAScrape(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.motte.busy["native:a"] = ""
	r.load("a")
	r.d.Advance(time.Minute)
	r.store.onStats = func() {
		ws, _ := r.store.Wants(t.Context())
		for _, w := range ws {
			if w.Kind == mirror.WantReconcile {
				if err := r.store.Reconciled(t.Context(), "a", map[string]string{"main": ""}, r.d.Now(), w.Version, 0); err != nil {
					t.Error(err)
				}
			}
		}
	}
	if age := r.gauge("ward_mirror_change_age_seconds"); age < 60 {
		t.Errorf("age = %v while the push of the found ref is still to come", age)
	}
	if known, _ := r.store.HasMirror(t.Context(), "a"); !known {
		t.Error("the reconcile did not end during the scrape")
	}
}

func TestAMirrorThatReturnsGetsTheChangesOfItsAbsence(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.change("a", "main")
	r.start("a", "a-second")
	r.round()
	r.start("a")
	c := r.change("a", "main")
	r.round()
	r.want("a", "main", c)
	r.start("a", "a-second")
	r.round()
	r.want("a-second", "main", c)
}
