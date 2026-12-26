package mirror

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"go.majorcontext.com/motte/signing"

	"go.majorcontext.com/ward/internal/gitcred"
	"go.majorcontext.com/ward/internal/gitcred/passwordfile"
	"go.majorcontext.com/ward/internal/gitremote"
	"go.majorcontext.com/ward/internal/gitremote/fakeremote"
	"go.majorcontext.com/ward/internal/mottegrant"
	"go.majorcontext.com/ward/internal/syncer"
)

type recordStore struct {
	Store
	mu     sync.Mutex
	pushed map[string]string
	failed map[string]Class
}

func (s *recordStore) RecordPush(_ context.Context, _, ref string, _ int64, pushed string, _ time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pushed[ref] = pushed
	return nil
}

func (s *recordStore) RecordFailure(_ context.Context, _, ref string, _ int64, class Class, _ string, _, _ time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failed[ref] = class
	return nil
}

func (s *recordStore) SetPushed(context.Context, string, string, string) error { return nil }

type scripted struct {
	syncer.Syncer
	script []step
	calls  int
}

func (s *scripted) Push(_ context.Context, req syncer.PushRequest) (map[string]syncer.Result, error) {
	s.calls++
	return s.script[s.calls-1](req)
}

func (s *scripted) Trim(context.Context) (syncer.CacheState, error) { return syncer.CacheState{}, nil }

type step func(syncer.PushRequest) (map[string]syncer.Result, error)

func results(update, gone syncer.Result) step {
	return func(syncer.PushRequest) (map[string]syncer.Result, error) {
		return map[string]syncer.Result{"refs/heads/update": update, "refs/heads/gone": gone}, nil
	}
}

var (
	ok         = syncer.Result{Outcome: gitremote.OK}
	stale      = syncer.Result{Outcome: gitremote.Stale}
	sourceFail = syncer.Result{Err: &syncer.SourceError{Err: errors.New("fetch"), Transport: true}}
)

func TestASourceFailureDelaysNoDelete(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		script []step
		class  Class
	}{
		"first push": {[]step{results(sourceFail, ok)}, ClassMotte},
		"stale push": {[]step{results(stale, stale), results(sourceFail, ok)}, ClassMotte},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			key, err := signing.Generate()
			if err != nil {
				t.Fatal(err)
			}
			secret := filepath.Join(t.TempDir(), "secret")
			if err := os.WriteFile(secret, []byte("s"), 0o600); err != nil {
				t.Fatal(err)
			}
			st := &recordStore{pushed: map[string]string{}, failed: map[string]Class{}}
			e := &Engine{store: st, syncer: &scripted{script: c.script}, remote: fakeremote.New(), clock: realClock{}, log: slog.New(slog.DiscardHandler),
				motte: motteSigner{cfg: MotteConfig{URL: "http://motte", Kid: "k", Key: key}, grants: &mottegrant.Cache{Signer: mottegrant.Signer{Kid: "k", Key: key}}},
				creds: map[string]gitcred.Credential{"m": passwordfile.Credential{User: "u", File: secret}}}
			e.m = newMetrics(e)
			e.run(t.Context(), Entry{Name: "m", Repo: "native:r", Remote: "https://remote"}, []*target{
				{ref: Ref{Name: "update"}, git: "refs/heads/update", commit: "c1"},
				{ref: Ref{Name: "gone"}, git: "refs/heads/gone"},
			}, false)
			if st.failed["update"] != c.class {
				t.Fatalf("failed = %v, want the update to fail with class %s", st.failed, c.class)
			}
			if _, ok := st.pushed["gone"]; !ok || len(st.failed) != 1 {
				t.Fatalf("pushed = %v, failed = %v: the delete must go through", st.pushed, st.failed)
			}
		})
	}
}

func TestAWholeCallErrorKeepsTheSourceFailures(t *testing.T) {
	t.Parallel()
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("s"), 0o600); err != nil {
		t.Fatal(err)
	}
	key, err := signing.Generate()
	if err != nil {
		t.Fatal(err)
	}
	st := &recordStore{pushed: map[string]string{}, failed: map[string]Class{}}
	denied := func(syncer.PushRequest) (map[string]syncer.Result, error) {
		return map[string]syncer.Result{"refs/heads/update": sourceFail, "refs/heads/gone": {Err: &gitremote.Error{Kind: gitremote.KindAuth, Err: errors.New("push")}}}, nil
	}
	e := &Engine{store: st, syncer: &scripted{script: []step{denied}}, remote: fakeremote.New(), clock: realClock{}, log: slog.New(slog.DiscardHandler),
		motte: motteSigner{cfg: MotteConfig{URL: "http://motte", Kid: "k", Key: key}, grants: &mottegrant.Cache{Signer: mottegrant.Signer{Kid: "k", Key: key}}},
		creds: map[string]gitcred.Credential{"m": passwordfile.Credential{User: "u", File: secret}}}
	e.m = newMetrics(e)
	e.run(t.Context(), Entry{Name: "m", Repo: "native:r", Remote: "https://remote"}, []*target{
		{ref: Ref{Name: "update"}, git: "refs/heads/update", commit: "c1"},
		{ref: Ref{Name: "gone"}, git: "refs/heads/gone"},
	}, false)
	if st.failed["update"] != ClassMotte || st.failed["gone"] != ClassRemoteAuth {
		t.Fatalf("failed = %v, want the update motte and the delete remote_auth", st.failed)
	}
}

type failingWant struct{ Store }

func (failingWant) RequestWant(context.Context, string, string, string, int64, time.Time) error {
	return errors.New("database unavailable")
}

func TestStartReturnsAStoreFailure(t *testing.T) {
	t.Parallel()
	e := &Engine{store: failingWant{}, clock: realClock{}}
	if err := e.Start(context.Background()); err == nil {
		t.Fatal("Start hid the store failure: a service would serve with mirroring stopped")
	}
}

func TestNoOperatorGrantIsSignedWhileWardPolls(t *testing.T) {
	t.Parallel()
	m := motteSigner{cfg: MotteConfig{URL: "http://motte.invalid"}, polls: true}
	if _, err := m.operator().Subscriptions(t.Context()); !errors.Is(err, errPolls) {
		t.Fatalf("operator call = %v, want a refusal before the request", err)
	}
}
