package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	registry "go.majorcontext.com/motte/identity/devicekey"
	"go.majorcontext.com/motte/meta"
	"go.majorcontext.com/motte/signing"

	"go.majorcontext.com/ward/internal/check"
	"go.majorcontext.com/ward/internal/land"
	"go.majorcontext.com/ward/internal/state/memory"
	"go.majorcontext.com/ward/internal/token"
	"go.majorcontext.com/ward/internal/workflow/local"
	"go.majorcontext.com/ward/wardapi"
)

func publicServer(t *testing.T) (*Server, string) {
	t.Helper()
	key, err := signing.Generate()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	tok, err := token.Signer{Kid: "k", Key: key}.Mint(token.Claims{Scope: token.ScopeLandsRead, Repo: "r", Exp: now.Add(time.Minute).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	return New(Deps{Verifier: token.NewVerifier(token.Key{Kid: "k", Public: key.Public(), Scopes: []token.Scope{token.ScopeLandsRead}}), Now: func() time.Time { return now }}), tok
}

func TestPublicReadersAreFewAtOneTime(t *testing.T) {
	t.Parallel()
	s, tok := publicServer(t)
	in, out := make(chan struct{}), make(chan struct{})
	h := s.publicOr(nil, func(*heldAnswer, *http.Request, land.Public) { in <- struct{}{}; <-out })
	ask := func() *httptest.ResponseRecorder {
		r, w := httptest.NewRequestWithContext(t.Context(), "GET", "/v1/lands", nil), httptest.NewRecorder()
		r.Header.Set("Authorization", "Bearer "+tok)
		h(w, r)
		return w
	}
	done := make(chan struct{})
	for range publicReaders {
		go func() { ask(); done <- struct{}{} }()
		<-in
	}
	if w := ask(); w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "1" || w.Header().Get("Cache-Control") != noAge {
		t.Errorf("one more = %d %v %s", w.Code, w.Header(), w.Body)
	}
	out <- struct{}{}
	<-done
	go func() { ask(); done <- struct{}{} }()
	<-in
	close(out)
	for range publicReaders {
		<-done
	}
}

type slowReader struct {
	http.ResponseWriter
	in, out chan struct{}
}

func (s slowReader) Write([]byte) (int, error) { s.in <- struct{}{}; <-s.out; return 0, nil }

func TestACallerThatReadsSlowlyHoldsNoPlace(t *testing.T) {
	t.Parallel()
	s, tok := publicServer(t)
	h := s.publicOr(nil, func(w *heldAnswer, _ *http.Request, _ land.Public) { writeError(w, codeNotFound, "not found") })
	r := httptest.NewRequestWithContext(t.Context(), "GET", "/v1/lands", nil)
	r.Header.Set("Authorization", "Bearer "+tok)
	slow := slowReader{httptest.NewRecorder(), make(chan struct{}), make(chan struct{})}
	done := make(chan struct{})
	for range publicReaders {
		go func() { h(slow, r); done <- struct{}{} }()
		<-slow.in
	}
	w := httptest.NewRecorder()
	if h(w, r); w.Code != http.StatusNotFound {
		t.Errorf("one more = %d %s", w.Code, w.Body)
	}
	close(slow.out)
	for range publicReaders {
		<-done
	}
}

type deadlineWriter struct {
	http.ResponseWriter
	set *[]time.Time
}

func (w deadlineWriter) SetWriteDeadline(t time.Time) error { *w.set = append(*w.set, t); return nil }

func TestLargeAnswersForSlowCallersAreFew(t *testing.T) {
	t.Parallel()
	s, tok := publicServer(t)
	h := s.publicOr(nil, func(w *heldAnswer, _ *http.Request, _ land.Public) { _, _ = w.Write(make([]byte, smallAnswer+1)) })
	r := httptest.NewRequestWithContext(t.Context(), "GET", "/v1/lands", nil)
	r.Header.Set("Authorization", "Bearer "+tok)
	slow, done := slowReader{httptest.NewRecorder(), make(chan struct{}), make(chan struct{})}, make(chan struct{})
	for range publicWriters {
		go func() { h(slow, r); done <- struct{}{} }()
		<-slow.in
	}
	w := httptest.NewRecorder()
	if h(w, r); w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "1" || w.Header().Get("Cache-Control") != noAge {
		t.Errorf("one more = %d %v", w.Code, w.Header())
	}
	close(slow.out)
	for range publicWriters {
		<-done
	}
	var set []time.Time
	h(deadlineWriter{httptest.NewRecorder(), &set}, r)
	if len(s.writers) != 0 || len(set) != 2 || set[0].IsZero() || time.Until(set[0]) > writeTime || !set[1].IsZero() {
		t.Errorf("%d places held, deadlines %v", len(s.writers), set)
	}
}

func TestAnOutputIsShownOnlyForTheChangeOfTheLand(t *testing.T) {
	t.Parallel()
	pub := land.Public{Outputs: []string{"unit"}}
	l := land.Land{State: land.Landed, Tree: "t", Trial: &land.Trial{FromTree: "b", Views: []land.View{{Tree: "tv", BaseTree: "bv"}}}}
	for _, c := range []struct {
		name, tree, base string
		open, want       bool
	}{
		{"unit", "t", "b", false, true}, {"unit", "tv", "bv", false, true}, {"unit", "t", "b", true, false}, {"guard", "t", "b", false, false},
		{"unit", "t", "other", false, false}, {"unit", "t", "", false, false}, {"unit", "t", "bv", false, false}, {"unit", "other", "b", false, false},
	} {
		run := check.Run{Request: check.Request{Check: check.Check{Name: c.name}, Tree: c.tree, BaseTree: c.base, Open: c.open}}
		if got := showsOutput(pub, l, run); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
	pub.UnlandedOutputs = true
	l.Checks = []land.CheckState{{Name: "unit", State: check.Pass, RequestID: "pass"}, {Name: "unit", State: check.Flaky, RequestID: "flaky"},
		{Name: "unit", State: check.Fail, RequestID: "fail"}, {Name: "unit", State: check.Pending, RequestID: "pending"}, {Name: "guard", State: check.Pass, RequestID: "guard"}}
	for _, c := range []struct {
		id, name   string
		open, want bool
	}{{"pass", "unit", false, true}, {"flaky", "unit", false, true}, {"pass", "unit", true, false}, {"fail", "unit", false, false}, {"pending", "unit", false, false}, {"guard", "guard", false, false}, {"other", "unit", false, false}} {
		run := check.Run{Request: check.Request{ID: c.id, Check: check.Check{Name: c.name}, Tree: "other", BaseTree: "other", Open: c.open}}
		if got := showsOutput(pub, l, run); got != c.want {
			t.Errorf("a run of another change %+v: %v", c, got)
		}
	}
	pub.UnlandedOutputs, l.Trial = false, nil
	if showsOutput(pub, l, check.Run{Request: check.Request{Check: check.Check{Name: "unit"}, Tree: "t"}}) {
		t.Error("a land with no trial shows an output")
	}
}

func TestAPublicLandShowsARevokedKeyAsACancel(t *testing.T) {
	t.Parallel()
	v := publicViewOf(land.Land{State: land.Failed, Tip: "t", Error: &land.Error{Code: land.CodeKeyRevoked, Message: "m"}}, nil)
	if v.Error == nil || v.Error.Code != wardapi.CodeLandCanceled || v.Tip != "" {
		t.Fatalf("land = %+v, %+v", v, v.Error)
	}
	l := land.Land{State: land.Landed, Tip: "t", FastForward: true, Checks: []land.CheckState{{Name: "unit", State: "waived", Until: "u"}, {Name: "hidden"}}}
	if v := publicViewOf(l, []string{"unit"}); v.Tip != "t" || !v.FastForward || len(v.Checks) != 1 || v.Checks[0].Until != "u" {
		t.Errorf("landed = %+v", v)
	}
	if v := publicViewOf(l, nil); v.Checks == nil || len(v.Checks) != 0 {
		t.Errorf("checks with no listed name = %+v", v.Checks)
	}
}

func TestAFailureOfAPublicReadIsNotKept(t *testing.T) {
	t.Parallel()
	s, tok := publicServer(t)
	s.d.Logger = slog.New(slog.DiscardHandler)
	r := httptest.NewRequestWithContext(t.Context(), "GET", "/v1/lands", nil)
	r.Header.Set("Authorization", "Bearer "+tok)
	for name, view := range map[string]func(*heldAnswer, *http.Request, land.Public){
		"error": func(w *heldAnswer, r *http.Request, _ land.Public) { s.publicFailure(w, r, io.ErrUnexpectedEOF) },
		"panic": func(*heldAnswer, *http.Request, land.Public) { panic("view") },
	} {
		w := httptest.NewRecorder()
		func() {
			defer func() { _ = recover() }()
			s.publicOr(nil, view)(w, r)
		}()
		if got := w.Header().Get("Cache-Control"); got != noAge || len(s.readers) != 0 {
			t.Errorf("%s: Cache-Control %q, %d places held", name, got, len(s.readers))
		}
	}
}

func TestALandKeepsWhetherItsTokenHasTheScopeForReservedPaths(t *testing.T) {
	t.Parallel()
	key, _ := signing.Generate()
	st, now := memory.New(), time.Now()
	lands := land.New(land.Config{URL: "http://127.0.0.1:1", Kid: "k", Key: key}, st, nil, nil, nil, local.Factory)
	if err := lands.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	s := New(Deps{Verifier: token.NewVerifier(token.Key{Kid: "k", Public: key.Public(), Scopes: []token.Scope{token.ScopeLand, token.ScopeLandReserved}}), Land: lands, Now: func() time.Time { return now }})
	head := strings.Repeat("a", 40)
	for id, scope := range map[string]token.Scope{"land-plain": token.ScopeLand, "land-reserved": token.ScopeLandReserved, "land-no-head": token.ScopeLandReserved} {
		tok, _ := token.Signer{Kid: "k", Key: key}.Mint(token.Claims{Scope: scope, Repo: "r", Exp: now.Add(time.Minute).Unix()})
		r := httptest.NewRequest(http.MethodPost, "/v1/lands", strings.NewReader(`{"id":"`+id+`","repo":"r","branch":"b","head":"`+map[bool]string{true: head}[id != "land-no-head"]+`"}`))
		r.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		l, ok, err := st.Land(t.Context(), id)
		if id == "land-no-head" && (w.Code != http.StatusBadRequest || ok) || id != "land-no-head" && (w.Code != http.StatusAccepted || err != nil || l.Head != head || l.Reserved != (scope == token.ScopeLandReserved)) {
			t.Fatalf("a land with the scope %s = %d %s, stored %+v %v", scope, w.Code, w.Body, l, err)
		}
	}
}

func TestAnOwnerHoldsWaitingReadsOnlyUpToALimitInOneRepositoryAndInAll(t *testing.T) {
	t.Parallel()
	key, _ := signing.Generate()
	now := time.Now()
	lands := land.New(land.Config{URL: "http://127.0.0.1:1", Kid: "k", Key: key}, memory.New(), nil, nil, nil, local.Factory)
	if err := lands.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	s := New(Deps{Verifier: token.NewVerifier(token.Key{Kid: "k", Public: key.Public(), Scopes: []token.Scope{token.ScopeLand}}), Land: lands, Now: func() time.Time { return now }})
	read := func(query, repo string) int {
		tok, _ := token.Signer{Kid: "k", Key: key}.Mint(token.Claims{Scope: token.ScopeLand, Repo: repo, Exp: now.Add(time.Minute).Unix()})
		r := httptest.NewRequest(http.MethodGet, "/v1/lands/land-none"+query, nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w.Code
	}
	s.limits.waits, s.limits.total = map[waiter]int{{owner: "key:k", repo: "r"}: maxWaitsInRepo - 1, {owner: "key:k", all: true}: maxWaitsInRepo - 1}, maxWaitsInRepo-1
	got := []int{read("?wait=1", "r"), s.limits.total, len(s.limits.waits)}
	s.limits.waits[waiter{owner: "key:k", repo: "r"}]++
	got = append(got, read("?wait=1", "r"), read("", "r"), read("?wait=1", "other"), len(s.limits.waits))
	s.limits.waits[waiter{owner: "key:k", all: true}] = maxWaitsOfOwner
	got = append(got, read("?wait=1", "other"))
	s.limits.waits, s.limits.total = nil, maxWaits
	got = append(got, read("?wait=1", "other"))
	if want := []int{404, maxWaitsInRepo - 1, 2, 429, 404, 404, 2, 429, 429}; !slices.Equal(got, want) {
		t.Fatalf("answers = %v, want %v", got, want)
	}
}

type noKeys struct{}

func (noKeys) Keys(context.Context) ([]meta.Key, error) {
	return nil, errors.New("the registry is away")
}

func TestARevokeThatWardCannotReadBackSaysThatItIsNotInForce(t *testing.T) {
	t.Parallel()
	key, _ := signing.Generate()
	st, now := memory.New(), time.Now()
	if err := st.CreateKey(t.Context(), meta.Key{Kid: "dk_a", Class: meta.KeyFile, CreatedAt: now}, meta.Actor{}); err != nil {
		t.Fatal(err)
	}
	lands := land.New(land.Config{URL: "http://127.0.0.1:1", Kid: "k", Key: key}, st, nil, nil, nil, local.Factory)
	for _, c := range []struct {
		read registry.Keys
		want int
		text string
	}{{noKeys{}, http.StatusServiceUnavailable, "not yet in force"}, {st, http.StatusNoContent, ""}} {
		s := New(Deps{Verifier: token.NewVerifier(token.Key{Kid: "k", Public: key.Public(), Scopes: []token.Scope{token.ScopeOperator}}), Land: lands, Keys: st, KeyVerifier: &registry.Verifier{Keys: c.read}, Now: func() time.Time { return now }})
		tok, _ := token.Signer{Kid: "k", Key: key}.Mint(token.Claims{Scope: token.ScopeOperator, Exp: now.Add(time.Minute).Unix()})
		r := httptest.NewRequest(http.MethodDelete, "/v1/keys/dk_a", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		keys, _ := st.Keys(t.Context())
		if w.Code != c.want || !strings.Contains(w.Body.String(), c.text) || keys[0].RevokedAt.IsZero() {
			t.Fatalf("revoke = %d %s, stored %+v, want %d %q and a stored revoke", w.Code, w.Body, keys, c.want, c.text)
		}
	}
}
