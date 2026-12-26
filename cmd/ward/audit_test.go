package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.majorcontext.com/motte/api"
	"go.majorcontext.com/motte/grant"
	"go.majorcontext.com/motte/signing"

	"go.majorcontext.com/ward/internal/token"
	"go.majorcontext.com/ward/internal/wardtest"
)

// auditText is an audit entry without its ID and time, which it checks.
func auditText(t *testing.T, e api.AuditEntry) string {
	t.Helper()
	if at, err := time.Parse(time.RFC3339Nano, e.At); err != nil || at.IsZero() || !strings.HasPrefix(e.ID, "au_") || e.RequestID != "" {
		t.Errorf("entry %+v: want an id, a time and no request id", e)
	}
	return strings.Join([]string{e.Route, e.Repo, e.Ref, e.Result, e.Principal, e.Device, e.Agent, e.Label, e.Class}, "|")
}

func TestAuditNamesWhoLandedInWardAndInMotte(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	base, now := h.seedChecked(unitChecks), time.Now()
	sign := func(k *signing.Private, kid, subject string, scope token.Scope, repo string) string {
		tok, err := token.Signer{Kid: kid, Key: k}.Mint(token.Claims{Scope: scope, Repo: repo, Subject: subject, Exp: now.Add(time.Minute).Unix()})
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	device, agent := wardtest.MustGenerate(t), wardtest.MustGenerate(t)
	dk, ak := signing.KeyID("dk_", device.Public()), signing.KeyID("ak_", agent.Public())
	op, ops := h.Token(token.ScopeOperator, ""), sign(h.CallerSK, "c", "ops@example.test", token.ScopeOperator, "")
	send := func(method, path, tok string, body any, want int) []byte {
		t.Helper()
		raw, _ := json.Marshal(body)
		code, out := p.Do(method, path, tok, raw, nil)
		if code != want {
			t.Fatalf("%s %s = %d %s, want %d", method, path, code, out, want)
		}
		return out
	}
	key := map[string]any{"principal": "dev@example.test", "public_key": base64.StdEncoding.EncodeToString(device.Public().Raw()), "class": "enclave", "scopes": []string{"land"}, "repos": []string{h.Repo}}
	send("POST", "/v1/keys", ops, key, http.StatusCreated)
	send("POST", "/v1/keys", ops, key, http.StatusConflict)
	var user struct{ Token string }
	_ = json.Unmarshal(send("POST", "/v1/tokens", op, map[string]any{"principal": "user@example.test", "scope": "land", "repos": []string{h.Repo}}, http.StatusCreated), &user)
	delegation, err := grant.MintDelegation(device, grant.Delegation{Kid: dk, AgentKey: base64.StdEncoding.EncodeToString(agent.Public().Raw()), AgentKid: ak,
		Principal: "dev@example.test", Scopes: []string{"land"}, Repos: []string{h.Repo}, Label: "bot", Iat: now.Unix(), Exp: now.Add(time.Hour).Unix()})
	if err != nil {
		t.Fatal(err)
	}

	land := func(tok, name string) {
		t.Helper()
		body := h.landBody("feature/"+name, map[string]any{"id": "land-of-" + name, "delete_branch": name == "b"})
		if code, out := p.Do("POST", "/v1/lands", tok, body, nil); code != http.StatusAccepted || strings.Contains(string(out), "example.test") {
			t.Fatalf("land of %s = %d %s, want 202 and no actor", name, code, out)
		}
	}
	for _, name := range []string{"a", "b", "c", "d"} {
		h.branchFrom(base, "feature/"+name, name+".txt", name+"\n")
	}
	land(sign(h.CallerSK, "c", "svc@example.test", token.ScopeLand, h.Repo), "a")
	first := run.next()
	land(sign(agent, ak, "", token.ScopeLand, h.Repo)+" "+delegation, "b")
	land(h.landToken(h.Repo), "b")
	land(user.Token, "c")
	land(h.landToken(h.Repo), "d")
	p.answer(first, "pass", "ok")
	reqs := []runnerRequest{run.next(), run.next(), run.next()}
	for i, status := range []string{"pass", "pass", "fail"} {
		p.answer(reqs[i], status, "ok")
	}
	h.awaitLand(p, "land-of-b", "landed")
	h.awaitLand(p, "land-of-c", "landed")
	h.awaitLand(p, "land-of-d", "failed")
	send("DELETE", "/v1/keys/"+ak, op, nil, http.StatusNoContent)

	svc, byAgent := "|svc@example.test||||", "|dev@example.test|"+dk+"|"+ak+"|bot|"
	person := "|user@example.test||||"
	inMotte, _, err := h.OperatorClient().Audit(t.Context(), api.AuditFilter{Repo: h.Repo}, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range inMotte {
		got = append(got, auditText(t, e))
	}
	slices.Sort(got)
	onMain := "land|" + h.Repo + "|main|"
	want := []string{onMain + "landed" + byAgent, onMain + "landed" + svc, onMain + "landed" + person, "ref|" + h.Repo + "|feature/b|deleted" + byAgent}
	if slices.Sort(want); !slices.Equal(got, want) {
		t.Errorf("motte audit = %q, want %q", got, want)
	}

	a, b, c, d := onMain+"landed"+svc, onMain+"landed"+byAgent+"enclave", onMain+"landed"+person, onMain+"check_failed|c||||"
	added, revoked := "key-add||"+dk+"|added|ops@example.test||||", "key-revoke||"+ak+"|revoked|c||||"
	for _, q := range []struct {
		query url.Values
		want  []string
	}{
		{url.Values{}, []string{revoked, c, b, d, a, added}},
		{url.Values{"limit": {"1"}}, []string{revoked, c, b, d, a, added}},
		{url.Values{"limit": {"4"}}, []string{revoked, c, b, d, a, added}},
		{url.Values{"repo": {h.Repo}}, []string{c, b, d, a}},
		{url.Values{"principal": {"c"}}, []string{revoked, d}},
		{url.Values{"kid": {dk}}, []string{b}},
		{url.Values{"kid": {ak}, "since": {now.Add(-time.Minute).Format(time.RFC3339)}}, []string{b}},
		{url.Values{"since": {now.Add(time.Hour).Format(time.RFC3339)}}, nil},
	} {
		var got []string
		for more := true; more; more = q.query.Get("cursor") != "" {
			var page api.AuditPage
			if json.Unmarshal(send("GET", "/v1/audit?"+q.query.Encode(), op, nil, http.StatusOK), &page) != nil || page.Entries == nil {
				t.Fatalf("audit %v: want a page with a list of entries", q.query)
			}
			if l, _ := strconv.Atoi(q.query.Get("limit")); l > 0 && len(page.Entries) != min(l, len(q.want)-len(got)) {
				t.Errorf("a page of %d holds %d entries", l, len(page.Entries))
			}
			for _, e := range page.Entries {
				got = append(got, auditText(t, e))
			}
			q.query.Set("cursor", page.Cursor)
		}
		if !slices.Equal(got, q.want) {
			t.Errorf("audit %v = %q, want %q", q.query, got, q.want)
		}
	}
	for _, query := range []string{"since=yesterday", "cursor=nope", "limit=0", "limit=x"} {
		send("GET", "/v1/audit?"+query, op, nil, http.StatusBadRequest)
	}
	for subject, want := range map[string]int{strings.Repeat("s", 256): http.StatusAccepted, strings.Repeat("s", 257): http.StatusBadRequest, "a\nb": http.StatusBadRequest} {
		if code, out := p.Do("POST", "/v1/lands", sign(h.CallerSK, "c", subject, token.ScopeLand, h.Repo), h.landBody("feature/d", nil), nil); code != want {
			t.Errorf("land for the subject %q = %d %s, want %d", subject, code, out, want)
		}
	}
	send("GET", "/v1/audit", h.landToken(h.Repo), nil, http.StatusForbidden)
	for _, tok := range []string{"", user.Token, sign(device, dk, "", token.ScopeLand, h.Repo)} {
		send("GET", "/v1/audit", tok, nil, http.StatusUnauthorized)
	}
}

func TestAuditCommandPrintsEachPageBeforeItAsksForTheNext(t *testing.T) {
	t.Parallel()
	var out, errOut bytes.Buffer
	const row = "at  land  r  main  landed  p  dk_1  enclave  ak_1  bot\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := api.AuditPage{Entries: []api.AuditEntry{{At: "at", Route: "land", Repo: "r", Ref: "main", Result: "landed", Principal: "p", Device: "dk_1", Class: "enclave", Agent: "ak_1", Label: "bot"}}}
		if r.Header.Get("cf-access-token") != "a" {
			t.Error("the request lacks the access token of the proxy")
		}
		if r.URL.Query().Get("cursor") == "" {
			page.Cursor = "1.a"
		} else if out.String() != row {
			t.Errorf("output before the second page = %q, want %q", out.String(), row)
		}
		_ = json.NewEncoder(w).Encode(page)
	}))
	defer srv.Close()
	env := map[string]string{"WARD_URL": srv.URL, "WARD_TOKEN": "t", "WARD_ACCESS_TOKEN": "a"}
	if code := runAudit(t.Context(), nil, func(k string) string { return env[k] }, time.Now, &out, &errOut); code != 0 || out.String() != row+row {
		t.Errorf("exit %d, stdout %q, stderr %q, want 0 and the row twice", code, out.String(), errOut.String())
	}
}
