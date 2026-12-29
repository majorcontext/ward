package server

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.majorcontext.com/motte/signing"

	"go.majorcontext.com/ward/internal/land"
	"go.majorcontext.com/ward/internal/token"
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
