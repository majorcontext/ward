package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"go.majorcontext.com/motte/signing"

	"go.majorcontext.com/ward/internal/token"
	"go.majorcontext.com/ward/internal/wardtest"
)

type step func(*http.Request) (*http.Response, error)

func (f step) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func resp(code int, body string) step {
	return func(*http.Request) (*http.Response, error) {
		var r io.Reader = strings.NewReader(body)
		if body == "cut" {
			r = iotest.ErrReader(io.ErrUnexpectedEOF)
		}
		return &http.Response{StatusCode: code, Body: io.NopCloser(r)}, nil
	}
}
func drop(*http.Request) (*http.Response, error) { return nil, io.ErrUnexpectedEOF }
func stall(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}

func inTurn(steps ...step) step {
	return func(r *http.Request) (*http.Response, error) {
		s := steps[0]
		steps = steps[1:]
		return s(r)
	}
}

func TestLandCommandReadsAnAcceptedLandAgainAndSendsAPostAgainOnlyWhenNoLandStarted(t *testing.T) {
	work := t.TempDir()
	if err := os.CopyFS(work, os.DirFS(wardtest.WorkTemplate)); err != nil {
		t.Fatal(err)
	}
	objs := wardtest.CommitObjs(nil, "", "x", 1700000000)
	if err := wardtest.WriteLoose(filepath.Join(work, ".git"), objs); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{"refs/heads/b", "refs/remotes/origin/main"} {
		if err := wardtest.WriteRef(filepath.Join(work, ".git"), ref, objs[len(objs)-1].Id); err != nil {
			t.Fatal(err)
		}
	}
	queued, landed := resp(202, `{"id":"L1","ref":"main","state":"queued"}`), resp(200, `{"id":"L1","state":"landed","tip":"abc123"}`)
	const unknown = `{"error":{"code":"home_unknown","message":"no answer"}}`
	for name, c := range map[string]struct {
		post     step
		polls    []step
		exit     int
		requests int
		output   string
	}{
		"dropped poll":          {queued, []step{drop, drop, landed}, 0, 4, "tip abc123\n"},
		"too many reads":        {queued, []step{resp(429, ""), landed}, 0, 3, "tip abc123\n"},
		"bad gateway":           {queued, []step{resp(502, ""), resp(504, ""), landed}, 0, 4, "tip abc123\n"},
		"cut off answer":        {queued, []step{resp(200, "cut"), landed}, 0, 3, "tip abc123\n"},
		"cut off 401":           {queued, []step{resp(401, "cut"), landed}, 1, 2, "status 401 with no JSON body; land L1 may still finish"},
		"dropped POST":          {drop, []step{landed}, 1, 1, "the request failed"},
		"home known later":      {inTurn(resp(503, unknown), resp(503, unknown), queued), []step{landed}, 0, 4, "status 503: home_unknown: no answer; asking again\n"},
		"home never known":      {resp(503, unknown), nil, 1, 9, "home_unknown: no answer\n"},
		"home slowly unknown":   {resp(503, unknown), nil, 1, 5, "home_unknown: no answer\n"},
		"home refused":          {resp(503, `{"error":{"code":"home_unknown","details":{"refused":true}}}`), nil, 1, 1, "home_unknown"},
		"home unavailable":      {resp(503, `{"error":{"code":"home_unavailable"}}`), nil, 1, 1, "home_unavailable"},
		"page with no land":     {queued, []step{resp(200, "<html>restarting</html>"), landed}, 0, 3, "tip abc123\n"},
		"no land until the end": {queued, []step{resp(200, "<html>restarting</html>")}, 1, 0, "land L1"},
		"POST with no land":     {resp(200, "<html>restarting</html>"), []step{landed}, 1, 1, "status 200 with no land"},
		"recovers at the end":   {queued, append(slices.Repeat([]step{drop}, 16), landed), 0, 18, "tip abc123\n"},
		"poll that stalls":      {queued, []step{drop, stall}, 1, 0, "land L1"},
		"waived and landed":     {queued, []step{resp(200, `{"id":"L1","state":"landed","tip":"abc123","checks":[{"name":"review","state":"waived","until":"2026-12-08T00:00:00Z"}]}`)}, 0, 2, "waived review (until 2026-12-08T00:00:00Z)\n"},
		"reused and landed":     {queued, []step{resp(200, `{"id":"L1","state":"landed","tip":"abc123","checks":[{"name":"unit","state":"pass","tree":"1a2b3c4d5e6f7","reused":true},{"name":"unit","state":"pass","tree":"1a2b3c4d5e6f7","view":true,"reused":true}]}`)}, 0, 2, "reused unit\nreused unit on its inputs (tree 1a2b3c4d5e6f)\nlanded b"},
		"waived while checking": {resp(202, `{"id":"L1","state":"checking","checks":[{"name":"unit","state":"pending"},{"name":"review","state":"waived","until":"2026-12-08T00:00:00Z"}]}`), []step{landed}, 0, 2, "waived review (until 2026-12-08T00:00:00Z)\nchecking unit\n"},
		"checks that end": {resp(202, `{"id":"L1","state":"checking","checks":[{"name":"unit","state":"pending","tree":"t"},{"name":"lint","state":"pending","tree":"t"}]}`), []step{
			resp(200, `{"id":"L1","state":"checking","checks":[{"name":"unit","state":"pass","tree":"t"},{"name":"lint","state":"pending","tree":"t"}]}`),
			resp(200, `{"id":"L1","state":"checking","checks":[{"name":"unit","state":"pass","tree":"t"},{"name":"lint","state":"pending","tree":"t"}]}`),
			resp(200, `{"id":"L1","state":"checking","checks":[{"name":"unit","state":"flaky","tree":"t2"},{"name":"lint","state":"pending","tree":"t2"}]}`),
			resp(200, `{"id":"L1","state":"failed","checks":[{"name":"unit","state":"flaky","tree":"t2"},{"name":"lint","state":"fail","tree":"t2"}]}`)}, 1, 5, "land L1\nchecking unit\nchecking lint\npassed unit\npassed unit\nfailed lint\nward land: the land failed\n"},
		"behind two lands": {resp(202, `{"id":"L1","state":"queued","lands_before":2}`), []step{landed}, 0, 2, "land L1\nqueued, waiting for 2 lands before this one\nlanded b"},
		"behind one land":  {resp(202, `{"id":"L1","state":"queued","lands_before":1}`), []step{landed}, 0, 2, "land L1\nqueued, waiting for 1 land before this one\nlanded b"},
		"first in line":    {resp(202, `{"id":"L1","state":"queued","lands_before":0}`), []step{landed}, 0, 2, "land L1\nqueued\nlanded b"},
		"no list":          {queued, []step{landed}, 0, 2, "land L1\nqueued, and other lands can be before this one\nlanded b"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n, reads := 0, 0
				old := noRedirect.Transport
				t.Cleanup(func() { noRedirect.Transport = old })
				noRedirect.Transport = step(func(r *http.Request) (*http.Response, error) {
					n++
					if r.Method == http.MethodGet && r.URL.Path != "/v1/lands/L1" {
						t.Errorf("read of %s, want the land that the POST made", r.URL.Path)
					}
					if name == "home slowly unknown" {
						time.Sleep(9 * time.Second)
					}
					if r.Method == http.MethodPost {
						return c.post(r)
					}
					if want := map[bool]string{true: "10", false: "60"}[r.URL.Query().Get("state") == "checking"]; r.URL.Query().Get("wait") != want {
						t.Errorf("read with %s, want a wait of %s seconds", r.URL.RawQuery, want)
					}
					reads++
					return c.polls[min(reads-1, len(c.polls)-1)](r)
				})
				var out bytes.Buffer
				start := time.Now()
				code := runLand(t.Context(), []string{"-C", work, "native:r", "b"}, func(k string) string { return map[string]string{"WARD_URL": "http://ward.test", "WARD_TOKEN": "t"}[k] }, time.Now, &out, &out)
				if code != c.exit || (c.requests > 0 && n != c.requests) || !strings.Contains(out.String(), c.output) || time.Since(start) > landRetryWindow || strings.Contains(c.output, "unknown") && time.Since(start) > homeRetryWindow {
					t.Fatalf("exit %d after %d requests in %s\noutput: %s", code, n, time.Since(start), &out)
				}
			})
		})
	}
}

func TestLandCommandSendsTheBaseOfTheCallerAndNoBaseOutsideAGitWorkingTree(t *testing.T) {
	t.Parallel()
	for args, want := range map[string]string{"": `{"repo":"native:r","ref":"main","branch":"b","delete_branch":true}`, "--base,x,": `"base":"x"`} {
		var got string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			got += string(b)
			io.WriteString(w, `{"id":"L1","state":"landed"}`)
		}))
		defer srv.Close()
		env := map[string]string{"WARD_URL": srv.URL, "WARD_TOKEN": "t"}
		a := append(append([]string{"-C", t.TempDir()}, strings.Split(args, ",")...), "native:r", "b")
		if code := runLand(t.Context(), slices.DeleteFunc(a, func(s string) bool { return s == "" }), func(k string) string { return env[k] }, time.Now, io.Discard, io.Discard); code != 0 || !strings.Contains(got, strings.TrimSuffix(want, "}")) {
			t.Errorf("args %q: exit %d, sent %s, want %s", args, code, got, want)
		}
	}
}

func TestLandCommandSignsEachRequestAndSendsTheEdgeHeadersToWardAlone(t *testing.T) {
	t.Parallel()
	agent, delegation := delegatedAgent(t)
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("a redirect was followed") }))
	defer other.Close()
	clock, sent := time.Unix(2_000_000, 0), []string{}
	now := func() time.Time { return clock }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := token.VerifyWith(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), now, func(kid string) (token.Key, bool) {
			return token.Key{Public: agent.Public(), Scopes: []token.Scope{token.ScopeLand}}, kid == signing.KeyID("ak_", agent.Public())
		})
		if err != nil || c.Repo != "native:r" || c.Subject != "" || c.Exp > clock.Unix()+60 || r.Header.Get("Motte-Delegation") != delegation ||
			r.Header.Get("Edge-Id") != "id" || r.Header.Get("Edge-Secret") != "a: b" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("%s: claims %+v, %v, headers %v", r.Method, c, err, r.Header)
		}
		clock = clock.Add(time.Minute)
		if sent = append(sent, r.Method); len(sent) == 3 {
			http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
			return
		}
		io.WriteString(w, `{"id":"L1","state":"queued"}`)
	}))
	defer srv.Close()
	env := map[string]string{"WARD_URL": srv.URL, "WARD_AGENT_KEY_FILE": writeText(t, wardtest.PemOf(t, agent)), "WARD_DELEGATION_FILE": writeText(t, delegation+"\n"),
		"WARD_HEADERS_FILE": writeText(t, "Edge-Id: id\n\nedge-secret:a: b\nContent-Type: text/plain\n")}
	var errOut bytes.Buffer
	code := runLand(t.Context(), []string{"-C", t.TempDir(), "native:r", "b"}, func(k string) string { return env[k] }, now, io.Discard, &errOut)
	if code != 1 || !slices.Equal(sent, []string{"POST", "GET", "GET"}) || !strings.Contains(errOut.String(), "status 307") {
		t.Errorf("exit %d after %v: %s", code, sent, &errOut)
	}
}

func TestLandCommandSignsAPollAgainWhenItsSignerWasTooSlow(t *testing.T) {
	agent, delegation := delegatedAgent(t)
	env := map[string]string{"WARD_URL": "http://ward.test", "WARD_AGENT_KEY_FILE": writeText(t, wardtest.PemOf(t, agent)), "WARD_DELEGATION_FILE": writeText(t, delegation)}
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		var sent, tokens []string
		old := noRedirect.Transport
		t.Cleanup(func() { noRedirect.Transport = old })
		noRedirect.Transport = step(func(r *http.Request) (*http.Response, error) {
			sent, tokens = append(sent, r.Method), append(tokens, r.Header.Get("Authorization"))
			return resp(200, `{"id":"L1","state":"`+[]string{"queued", "landed"}[len(sent)-1]+`"}`)(r)
		})
		// The clock reads twice for each signature. The fourth read ends the first signature of the poll.
		reads, now := 0, time.Now()
		clock := func() time.Time {
			if reads++; reads == 4 {
				now = now.Add(time.Minute)
			}
			return now
		}
		var errOut bytes.Buffer
		code := runLand(t.Context(), []string{"-C", dir, "native:r", "b"}, func(k string) string { return env[k] }, clock, io.Discard, &errOut)
		if code != 0 || !slices.Equal(sent, []string{"POST", "GET"}) || tokens[0] == tokens[1] || !strings.Contains(errOut.String(), "the signer took longer") {
			t.Errorf("exit %d after %v: %s", code, sent, &errOut)
		}
	})
}

func TestLandCommandSignsWithTheScopeForReservedPathsOnlyWithAKeyFile(t *testing.T) {
	t.Parallel()
	key, _ := signing.Generate()
	var scopes []token.Scope
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, _ := token.VerifyWith(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), time.Now, func(string) (token.Key, bool) {
			return token.Key{Public: key.Public(), Scopes: []token.Scope{token.ScopeLandReserved}}, true
		})
		scopes = append(scopes, c.Scope)
		io.WriteString(w, `{"id":"L1","state":"landed"}`)
	}))
	defer srv.Close()
	for _, env := range []map[string]string{{"WARD_URL": srv.URL, "WARD_KID": "k", "WARD_KEY_FILE": writeText(t, wardtest.PemOf(t, key))}, {"WARD_URL": srv.URL, "WARD_TOKEN": "t"}} {
		code := runLand(t.Context(), []string{"-C", t.TempDir(), "--reserved", "--head", strings.Repeat("a", 40), "native:r", "b"}, func(k string) string { return env[k] }, time.Now, io.Discard, io.Discard)
		if want := map[bool]int{true: 2}[env["WARD_TOKEN"] != ""]; code != want || !slices.Equal(scopes, []token.Scope{token.ScopeLandReserved}) {
			t.Errorf("exit %d with the scopes %v, want %d and one land with the scope", code, scopes, want)
		}
	}
}
