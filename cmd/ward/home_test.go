package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.majorcontext.com/motte/api"
	"go.majorcontext.com/motte/grant"
	registry "go.majorcontext.com/motte/identity/devicekey"
	"go.majorcontext.com/motte/meta"
	"go.majorcontext.com/motte/signing"
	"go.majorcontext.com/motte/testserver"

	"go.majorcontext.com/ward/internal/state/memory"
	"go.majorcontext.com/ward/internal/token"
	"go.majorcontext.com/ward/internal/wardtest"
)

// front stands before a server. gate sees each request first and answers it when it returns true.
type front struct {
	*httptest.Server
	to   atomic.Pointer[url.URL]
	gate atomic.Pointer[func(http.ResponseWriter, *http.Request) bool]
}

func newFront(t *testing.T) *front {
	f := &front{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if g := f.gate.Load(); g == nil || !(*g)(w, r) {
			httputil.NewSingleHostReverseProxy(f.to.Load()).ServeHTTP(w, r)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *front) at(raw string) { u, _ := url.Parse(raw); f.to.Store(u) }

func (f *front) answer(status int, body string) {
	f.first(1<<30, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status); _, _ = io.WriteString(w, body) })
}

// first gives the next n requests to h.
func (f *front) first(n int64, h http.HandlerFunc) {
	left := &atomic.Int64{}
	left.Store(n)
	gate := func(w http.ResponseWriter, r *http.Request) bool {
		if left.Add(-1) < 0 {
			return false
		}
		h(w, r)
		return true
	}
	f.gate.Store(&gate)
}

func homesOf(h *harness, name, url string, key *signing.Private) string {
	raw, _ := json.Marshal(map[string]any{name: map[string]string{"url": url, "kid": signing.KeyID("sk_", key.Public()), "key_file": h.WriteFile("home.key", wardtest.PemOf(h.T, key))}})
	return string(raw)
}

func serverKeyBody(key *signing.Private, scopes []string, repo string) api.CreateKeyRequest {
	return api.CreateKeyRequest{Principal: "west", PublicKey: base64.StdEncoding.EncodeToString(key.Public().Raw()), Class: "server", Scopes: scopes, Repos: []string{repo}}
}

func must(t *testing.T, errs ...error) {
	t.Helper()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestLandsGoToTheHomeOfTheRepositoryThroughAMoveAndTheWayBack(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	motteFront, wardFront := newFront(t), newFront(t)
	motteKey, wardKey := wardtest.MustGenerate(t), wardtest.MustGenerate(t)
	motteKid, keys := signing.KeyID("sk_", motteKey.Public()), memory.New()
	near := &harness{wardtest.Build(t, testserver.Start(t, testserver.InMemory(), testserver.WithHomeAt("east", motteFront.URL, grant.Signer{Kid: motteKid, Key: motteKey})), nil)}
	east := &harness{wardtest.Build(t, testserver.Start(t, testserver.InMemory(), testserver.WithAudience(motteFront.URL), testserver.WithDeviceKeys(&registry.Verifier{Keys: keys})), nil)}
	motteFront.at(east.Motte.URL)
	east.Repo, east.RepoPath = near.Repo, near.RepoPath
	opNear, opEast, path := near.OperatorClient(), east.OperatorClient(), near.RepoPath
	_, err := opEast.CreateKey(ctx, serverKeyBody(motteKey, []string{"read", "write"}, near.Repo))
	must(t, err, opEast.PutRepo(ctx, path, api.PutRepoRequest{Name: "widgets", Owner: "o1"}),
		keys.CreateKey(ctx, meta.Key{Kid: motteKid, Principal: "west", Public: motteKey.Public().Raw(), Class: meta.KeyServer, Scopes: []string{"read", "write"}, Repos: []string{near.Repo}}, meta.Actor{}))

	runNear, runEast := newRunner(t), newRunner(t)
	pEast := east.startWard(wardtest.Opts{NoMirror: true, Runner: runEast, Env: map[string]string{"WARD_AUDIENCE": wardFront.URL, "WARD_LAND_REFS": "main"}})
	wardFront.at(pEast.URL)
	atNear := wardtest.Opts{NoMirror: true, Runner: runNear, Env: map[string]string{"WARD_HOMES": homesOf(near, "east", wardFront.URL, wardKey)}}
	pNear := near.startWard(atNear)
	body, _ := json.Marshal(serverKeyBody(wardKey, []string{"land"}, near.Repo))
	if code, out := pEast.Do("POST", "/v1/keys", east.Token(token.ScopeOperator, ""), body, nil); code != http.StatusCreated {
		t.Fatalf("register the key of near = %d %s", code, out)
	}
	listed := func(repo string) {
		t.Helper()
		if code, out := pEast.Do("PUT", "/v1/keys/"+signing.KeyID("sk_", wardKey.Public())+"/repos", east.Token(token.ScopeOperator, ""), []byte(`{"repos":["`+repo+`"]}`), nil); code != http.StatusNoContent {
			t.Fatalf("list %s = %d %s", repo, code, out)
		}
	}

	tok, err := token.Signer{Kid: "c", Key: near.CallerSK}.Mint(token.Claims{Scope: token.ScopeLand, Repo: near.Repo, Subject: "dev@example.test", Exp: time.Now().Add(time.Hour).Unix()})
	must(t, err)
	env, dir := map[string]string{"WARD_URL": pNear.URL, "WARD_TOKEN": tok}, t.TempDir()
	type running struct {
		out    *signalWriter
		errOut *bytes.Buffer
		code   chan int
	}
	start := func(ctx context.Context, branch string, args ...string) running {
		r := running{&signalWriter{want: "checking unit\n", seen: make(chan struct{})}, &bytes.Buffer{}, make(chan int, 1)}
		go func() {
			r.code <- runLand(ctx, append(append([]string{"-C", dir}, args...), near.Repo, branch), func(k string) string { return env[k] }, time.Now, r.out, r.errOut)
		}()
		return r
	}
	ends := func(r running, code int, stdout, stderr string) {
		t.Helper()
		if got := <-r.code; got != code || !strings.Contains(r.out.String(), stdout) || !strings.Contains(r.errOut.String(), stderr) {
			t.Fatalf("exit %d, want %d, %q and %q\nstdout: %s\nstderr: %s", got, code, stdout, stderr, r.out.String(), r.errOut.String())
		}
	}
	lands := func(p *wardProc, run *fakeRunner, branch string) {
		t.Helper()
		r := start(ctx, branch)
		p.answer(run.next(), "pass", "ok")
		ends(r, 0, "landed "+branch, "")
	}

	base := near.seedChecked(unitChecks)
	for _, name := range []string{"before", "lost", "bad", "stays", "cancel", "gone", "restart", "back"} {
		near.branchFrom(base, "feature/"+name, name+".txt", name+"\n")
	}
	near.branchFrom(base, "feature/conflict", "before.txt", "other\n")
	lands(pNear, runNear, "feature/before")

	const hold = "run_0000000000000001"
	rules := api.RefRules{Protected: []string{"main"}, Fixed: []string{}}
	_, err = opNear.StartHomeMove(ctx, path, "east")
	must(t, err)
	for done := false; !done; {
		pass, err := opNear.PassHomeMove(ctx, path, api.PassHomeMove{})
		must(t, err)
		done = pass.Complete
	}
	must(t, opNear.HoldHomeMove(ctx, path, api.HoldHomeMove{Token: hold, Seconds: 60}),
		opNear.SwitchHomeMove(ctx, path, api.SwitchHomeMove{Home: "east", Token: hold, Rules: rules, Guards: api.HomeGuards{Forward: []string{"main"}}}),
		opEast.SetProtectedRefs(ctx, near.Repo, rules.Protected))

	var posts atomic.Int64
	wardFront.first(1, func(_ http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		httputil.NewSingleHostReverseProxy(wardFront.to.Load()).ServeHTTP(httptest.NewRecorder(), r)
		panic(http.ErrAbortHandler)
	})
	lands(pEast, runEast, "feature/lost")
	if extra := runEast.extra(); posts.Load() != 1 || len(extra) != 0 {
		t.Errorf("%d lost answers and %d more requests of a check, want one land at the home", posts.Load(), len(extra))
	}

	r := start(ctx, "feature/bad")
	req := runEast.next()
	pEast.answer(req, "fail", "boom")
	ends(r, 1, "", "check_failed")
	if !strings.Contains(r.errOut.String(), "log_url: https://logs.example/"+req.RequestID) {
		t.Errorf("stderr = %s, want the address of the log at the home", r.errOut.String())
	}
	ends(start(ctx, "feature/conflict"), 1, "", "land_conflict: the branch changes paths that changed on the ref\nbefore.txt\n")
	ends(start(ctx, "feature/stays", "--ref", "other"), 1, "", "ref_not_allowed")
	listed("native:other")
	ends(start(ctx, "feature/stays"), 1, "", `home_refused: the server "east"`)
	listed(near.Repo)
	wardFront.answer(http.StatusBadGateway, "")
	ends(start(ctx, "feature/stays"), 1, "", `home_unavailable: the server "east"`)
	wardFront.gate.Store(nil)

	person, cancel := context.WithCancel(ctx)
	r = start(person, "feature/cancel")
	req = runEast.next()
	<-r.out.seen
	cancel()
	ends(r, 1, "", "may still finish")
	pEast.answer(req, "pass", "ok")
	if code, out := pNear.Do("POST", "/v1/lands", tok, near.landBody("feature/gone", map[string]any{"id": "land-of-a-lost-box"}), nil); code != http.StatusAccepted {
		t.Fatalf("land = %d %s", code, out)
	}
	pEast.answer(runEast.next(), "pass", "ok")

	r = start(ctx, "feature/restart")
	req = runEast.next()
	<-r.out.seen
	pNear.Stop()
	pNear = near.startWard(atNear)
	pEast.answer(req, "pass", "ok")
	ends(r, 0, "landed feature/restart", "")
	if got := near.awaitLand(pNear, "land-of-a-lost-box", "landed"); got.Tip == "" {
		t.Errorf("land of a box that went away = %+v", got)
	}

	for done := false; !done; {
		pass, err := opNear.PassHomeReturn(ctx, path)
		must(t, err)
		done = pass.Complete
	}
	_, err = opEast.StartHomeReturn(ctx, path, motteKid)
	must(t, err, opEast.HoldHomeMove(ctx, path, api.HoldHomeMove{Token: hold, Seconds: 60}))
	_, err = opNear.PassHomeReturn(ctx, path)
	must(t, err, opNear.CloseHomeReturn(ctx, path, hold), opNear.OpenHomeReturn(ctx, path))
	lands(pNear, runNear, "feature/back")
	near.awaitLand(pNear, "land-of-a-lost-box", "landed")
	if extra := append(runNear.extra(), runEast.extra()...); len(extra) != 0 {
		t.Errorf("requests of a check that no land asked for: %+v", extra)
	}

	results := func(h *harness, p *wardProc) []string {
		_, out := p.Do("GET", "/v1/audit?principal=dev@example.test", h.Token(token.ScopeOperator, ""), nil, nil)
		var page api.AuditPage
		must(t, json.Unmarshal(out, &page))
		var got []string
		for _, e := range page.Entries {
			got = append(got, strings.TrimSuffix(e.Result+" "+e.Class, " "))
		}
		slices.Reverse(got)
		return got
	}
	if got, want := fmt.Sprint(results(near, pNear)), "[landed"+strings.Repeat(" passed", 9)+" landed]"; got != want {
		t.Errorf("audit here = %s, want %s", got, want)
	}
	if got, want := fmt.Sprint(results(east, pEast)), "[landed server check_failed server land_conflict server landed server landed server landed server]"; got != want {
		t.Errorf("audit at the home = %s, want %s", got, want)
	}
}

func TestALandStopsWhenTheHomeIsUnknownOrGivesNoLand(t *testing.T) {
	h := newLandHarness(t)
	motte, home := newFront(t), newFront(t)
	motte.at(h.Motte.URL)
	key, server := wardtest.MustGenerate(t), wardtest.MustGenerate(t)
	const audience = "https://ward.example.test"
	p := h.startWard(wardtest.Opts{NoMirror: true, Env: map[string]string{"WARD_MOTTE_URL": motte.URL, "WARD_AUDIENCE": audience, "WARD_HOMES": homesOf(h, "east", home.URL, key)}})
	body, _ := json.Marshal(serverKeyBody(server, []string{"land"}, h.Repo))
	if code, out := p.Do("POST", "/v1/keys", h.Token(token.ScopeOperator, ""), body, nil); code != http.StatusCreated {
		t.Fatalf("register = %d %s", code, out)
	}
	fromServer, err := token.Signer{Kid: signing.KeyID("sk_", server.Public()), Key: server}.Mint(token.Claims{Scope: token.ScopeLand, Repo: h.Repo, Aud: audience, Exp: time.Now().Add(time.Minute).Unix(), OnBehalf: &token.OnBehalf{Principal: "dev@example.test"}})
	must(t, err)
	atEast, person := `{"repo":"`+h.Repo+`","home":"east"}`, h.landToken(h.Repo)
	for _, c := range []struct {
		name, tok string
		motte     int
		row       string
		home      int
		answer    string
		want      int
		code      string
		calls     int64
	}{
		{"motte refuses the read", person, 403, `{"error":{"code":"vcs_repo_forbidden","message":"the repository is not readable"}}`, 0, "", 503, `home_unknown","message":"motte refused`, 0},
		{"motte refuses the key", person, 401, `{"error":{"code":"unauthorized"}}`, 0, "", 503, `home_unknown","message":"motte refused`, 0},
		{"motte is down", person, 502, "", 0, "", 503, `home_unknown","message":"motte did not say`, 0},
		{"motte names no repository", person, 200, `{}`, 0, "", 503, "home_unknown", 0},
		{"a home with no ward here", person, 200, strings.Replace(atEast, "east", "west", 1), 0, "", 409, "home_elsewhere", 0},
		{"a land that another server passed on", fromServer, 200, atEast, 0, "", 409, "home_elsewhere", 0},
		{"no answer from the ward", person, 200, atEast, 502, "", 503, "home_unavailable", 2},
		{"a redirect", person, 200, atEast, 302, "", 503, "home_unavailable", 2},
		{"another land", person, 200, atEast, 202, `{"id":"land-0009","repo":"native:other"}`, 503, "home_unavailable", 2},
		{"a refused key", person, 200, atEast, 401, `{"error":{"code":"unauthorized"}}`, 403, "home_refused", 1},
		{"a refused change", person, 200, atEast, 400, `{"error":{"code":"land_invalid","message":"no"}}`, 400, "land_invalid", 1},
		{"a full queue", person, 200, atEast, 429, `{"error":{"code":"too_many_lands","message":"no"}}`, 429, "too_many_lands", 1},
	} {
		var calls, asked atomic.Int64
		motte.first(1<<30, func(w http.ResponseWriter, _ *http.Request) {
			asked.Add(1)
			w.WriteHeader(c.motte)
			_, _ = io.WriteString(w, c.row)
		})
		home.first(1<<30, func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(c.home)
			_, _ = io.WriteString(w, c.answer)
		})
		code, out := p.Do("POST", "/v1/lands", c.tok, h.landBody("feature/x", nil), nil)
		if code != c.want || !strings.Contains(string(out), `"code":"`+c.code) || calls.Load() != c.calls {
			t.Errorf("%s: %d %s after %d calls, want %d %s after %d", c.name, code, out, calls.Load(), c.want, c.code, c.calls)
		}
		if asked.Load() != 1 {
			t.Errorf("%s: ward asked motte %d times, want once", c.name, asked.Load())
		}
	}
	motte.gate.Store(nil)
	if _, out := p.Do("GET", "/v1/lands?repo="+h.Repo, person, nil, nil); !strings.Contains(string(out), `"items":[]`) {
		t.Errorf("lands of this ward = %s, want none", out)
	}
}
