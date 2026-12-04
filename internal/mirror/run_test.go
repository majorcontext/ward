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

	"github.com/majorcontext/motte/signing"

	"github.com/majorcontext/ward/internal/gitcred"
	"github.com/majorcontext/ward/internal/gitcred/passwordfile"
	"github.com/majorcontext/ward/internal/gitremote"
	"github.com/majorcontext/ward/internal/gitremote/fakeremote"
	"github.com/majorcontext/ward/internal/syncer"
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

func askCred(req syncer.PushRequest) (map[string]syncer.Result, error) {
	_, err := req.Source.Cred(context.Background())
	return map[string]syncer.Result{"refs/heads/update": {Err: &syncer.SourceError{Err: err}}, "refs/heads/gone": ok}, nil
}

func TestASourceFailureDelaysNoDelete(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		script []step
		key    bool
		class  Class
	}{
		"first push":    {[]step{results(sourceFail, ok)}, true, ClassMotte},
		"stale push":    {[]step{results(stale, stale), results(sourceFail, ok)}, true, ClassMotte},
		"no credential": {[]step{askCred}, false, ClassLocal},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			key, err := signing.Generate()
			if err != nil {
				t.Fatal(err)
			}
			if !c.key {
				key = nil
			}
			secret := filepath.Join(t.TempDir(), "secret")
			if err := os.WriteFile(secret, []byte("s"), 0o600); err != nil {
				t.Fatal(err)
			}
			st := &recordStore{pushed: map[string]string{}, failed: map[string]Class{}}
			e := &Engine{store: st, syncer: &scripted{script: c.script}, remote: fakeremote.New(), clock: realClock{}, log: slog.New(slog.DiscardHandler),
				motte: motteSigner{cfg: MotteConfig{URL: "http://motte", Kid: "k", Key: key}, clock: realClock{}},
				creds: map[string]gitcred.Credential{"m": passwordfile.Credential{User: "u", File: secret}}}
			e.m = newMetrics(st, realClock{})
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
		return map[string]syncer.Result{"refs/heads/update": sourceFail, "refs/heads/gone": {Err: &gitremote.Error{Stderr: "Authentication failed", Err: errors.New("push")}}}, nil
	}
	e := &Engine{store: st, syncer: &scripted{script: []step{denied}}, remote: fakeremote.New(), clock: realClock{}, log: slog.New(slog.DiscardHandler),
		motte: motteSigner{cfg: MotteConfig{URL: "http://motte", Kid: "k", Key: key}, clock: realClock{}},
		creds: map[string]gitcred.Credential{"m": passwordfile.Credential{User: "u", File: secret}}}
	e.m = newMetrics(st, realClock{})
	e.run(t.Context(), Entry{Name: "m", Repo: "native:r", Remote: "https://remote"}, []*target{
		{ref: Ref{Name: "update"}, git: "refs/heads/update", commit: "c1"},
		{ref: Ref{Name: "gone"}, git: "refs/heads/gone"},
	}, false)
	if st.failed["update"] != ClassMotte || st.failed["gone"] != ClassRemoteAuth {
		t.Fatalf("failed = %v, want the update motte and the delete remote_auth", st.failed)
	}
}

type failingWant struct{ Store }

func (failingWant) RequestWant(context.Context, string, string, string, int64) error {
	return errors.New("database unavailable")
}

func TestStartReturnsAStoreFailure(t *testing.T) {
	t.Parallel()
	e := &Engine{store: failingWant{}}
	if err := e.Start(context.Background()); err == nil {
		t.Fatal("Start hid the store failure: a service would serve with mirroring stopped")
	}
}
