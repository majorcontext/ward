package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"go.majorcontext.com/motte/grant"
	"go.majorcontext.com/motte/signing"

	"go.majorcontext.com/ward/internal/token"
	"go.majorcontext.com/ward/internal/wardtest"
	"go.majorcontext.com/ward/runnerproto"
)

func TestDeviceAndAgentKeysLandOnTheirRepositoryUntilRevoked(t *testing.T) {
	h := newLandHarness(t)
	p := h.startWard(wardtest.Opts{NoMirror: true})
	h.branchFrom(h.seedMain(), "feature/x", "c.txt", "c\n")
	op, device, agent := h.Token(token.ScopeOperator, ""), wardtest.MustGenerate(t), wardtest.MustGenerate(t)
	dk, ak := signing.KeyID("dk_", device.Public()), signing.KeyID("ak_", agent.Public())
	const other, second, id = "native:other", "native:second", "device-0001"
	own, land := []string{h.Repo, second}, []string{"land"}
	for _, c := range []struct {
		name, tok     string
		scopes, repos []string
		want          int
	}{
		{"with a land token", h.landToken(h.Repo), land, own, http.StatusForbidden},
		{"with no token", "", land, own, http.StatusUnauthorized},
		{"scope read", op, []string{"land", "read"}, own, http.StatusBadRequest},
		{"scope operator", op, []string{"operator"}, own, http.StatusBadRequest},
		{"no scope", op, nil, own, http.StatusBadRequest},
		{"no repository", op, land, nil, http.StatusBadRequest},
		{"a valid key", op, land, own, http.StatusCreated},
		{"a repeat", op, land, own, http.StatusConflict},
	} {
		body, _ := json.Marshal(map[string]any{"principal": "dev@example.test", "public_key": base64.StdEncoding.EncodeToString(device.Public().Raw()), "class": "file", "scopes": c.scopes, "repos": c.repos})
		for _, tail := range []string{"{}", strings.Repeat(" ", 16<<10)} {
			if code, _ := p.Do("POST", "/v1/keys", op, append(bytes.Clone(body), tail...), nil); code != http.StatusBadRequest {
				t.Errorf("register %s with %d bytes after the value = %d, want 400", c.name, len(tail), code)
			}
		}
		if code, out := p.Do("POST", "/v1/keys", c.tok, body, nil); code != c.want || code == http.StatusCreated && !strings.Contains(string(out), `"kid":"`+dk+`"`) {
			t.Errorf("register %s = %d %s, want %d", c.name, code, out, c.want)
		}
	}

	now := time.Now()
	sign := func(k *signing.Private, kid string, scope token.Scope, repo string, life time.Duration) string {
		tok, err := token.Signer{Kid: kid, Key: k}.Mint(token.Claims{Scope: scope, Repo: repo, Exp: now.Add(life).Unix()})
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	delegate := func(scope, repo string) string {
		d, err := grant.MintDelegation(device, grant.Delegation{Kid: dk, AgentKey: base64.StdEncoding.EncodeToString(agent.Public().Raw()), AgentKid: ak,
			Principal: "dev@example.test", Scopes: []string{scope}, Repos: []string{repo}, Label: "bot", Iat: now.Unix(), Exp: now.Add(time.Hour).Unix()})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	motteGrant, err := grant.Signer{Kid: dk, Key: device}.Mint(grant.Claims{Scope: grant.ScopeWrite, Repo: h.Repo, Exp: now.Add(time.Minute).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	byDevice, byAgent := sign(device, dk, token.ScopeLand, h.Repo, time.Minute), sign(agent, ak, token.ScopeLand, h.Repo, time.Minute)
	delegated := delegate("land", h.Repo)
	mine, theirs := h.landBody("feature/x", map[string]any{"id": id}), h.landBody("feature/x", map[string]any{"id": id, "repo": other})
	for _, c := range []struct {
		name, method, path, tok, delegation string
		body                                []byte
		want                                int
	}{
		{"device land", "POST", "/v1/lands", byDevice, "", mine, http.StatusAccepted},
		{"device reads its land", "GET", "/v1/lands/" + id, byDevice, "", nil, http.StatusOK},
		{"device reads an unknown land", "GET", "/v1/lands/nope", byDevice, "", nil, http.StatusUnauthorized},
		{"agent land with the header", "POST", "/v1/lands", byAgent, delegated, mine, http.StatusAccepted},
		{"agent land with the delegation in the credential", "POST", "/v1/lands", byAgent + " " + delegated, "", mine, http.StatusAccepted},
		{"agent with no delegation", "POST", "/v1/lands", byAgent, "", mine, http.StatusUnauthorized},
		{"delegation beyond the repositories", "POST", "/v1/lands", sign(agent, ak, token.ScopeLand, other, time.Minute), delegate("land", other), theirs, http.StatusUnauthorized},
		{"delegation beyond the scopes", "POST", "/v1/lands", byAgent, delegate("write", h.Repo), mine, http.StatusUnauthorized},
		{"token of an unlisted repository", "POST", "/v1/lands", sign(device, dk, token.ScopeLand, other, time.Minute), "", theirs, http.StatusUnauthorized},
		{"body of a listed repository that the token does not name", "POST", "/v1/lands", byDevice, "", h.landBody("feature/x", map[string]any{"id": id, "repo": second}), http.StatusUnauthorized},
		{"agent on a repository of the device that the delegation does not name", "POST", "/v1/lands", sign(agent, ak, token.ScopeLand, second, time.Minute), delegated, h.landBody("feature/x", map[string]any{"id": id, "repo": second}), http.StatusUnauthorized},
		{"HEAD of its land", "HEAD", "/v1/lands/" + id, byDevice, "", nil, http.StatusUnauthorized},
		{"scope operator", "POST", "/v1/lands", sign(device, dk, token.ScopeOperator, h.Repo, time.Minute), "", mine, http.StatusUnauthorized},
		{"ten minutes of life", "POST", "/v1/lands", sign(device, dk, token.ScopeLand, h.Repo, 10*time.Minute), "", mine, http.StatusUnauthorized},
		{"motte grant", "POST", "/v1/lands", motteGrant, "", mine, http.StatusUnauthorized},
		{"list of lands", "GET", "/v1/lands?repo=" + h.Repo, byDevice, "", nil, http.StatusUnauthorized},
		{"checks of a land", "GET", "/v1/lands/" + id + "/checks", byDevice, "", nil, http.StatusUnauthorized},
		{"list of checks", "GET", "/v1/checks?repo=" + h.Repo, byDevice, "", nil, http.StatusUnauthorized},
		{"key registry", "GET", "/v1/keys", byDevice, "", nil, http.StatusUnauthorized},
		{"token issue", "POST", "/v1/tokens", byDevice, "", mine, http.StatusUnauthorized},
	} {
		if code, out := p.Do(c.method, c.path, c.tok, c.body, map[string]string{"Motte-Delegation": c.delegation}); code != c.want {
			t.Errorf("%s: %s %s = %d %s, want %d", c.name, c.method, c.path, code, out, c.want)
		}
	}

	for _, c := range []struct {
		kid                   string
		revoke, device, agent int
	}{
		{"dk_unknown", http.StatusNotFound, http.StatusAccepted, http.StatusAccepted},
		{ak, http.StatusNoContent, http.StatusAccepted, http.StatusUnauthorized},
		{dk, http.StatusNoContent, http.StatusUnauthorized, http.StatusUnauthorized},
	} {
		if code, out := p.Do("DELETE", "/v1/keys/"+c.kid, op, nil, nil); code != c.revoke {
			t.Errorf("revoke %s = %d %s, want %d", c.kid, code, out, c.revoke)
		}
		d, _ := p.Do("POST", "/v1/lands", byDevice, mine, nil)
		a, _ := p.Do("POST", "/v1/lands", byAgent, mine, map[string]string{"Motte-Delegation": delegated})
		if d != c.device || a != c.agent {
			t.Errorf("after the revoke of %s: device = %d, agent = %d, want %d and %d", c.kid, d, a, c.device, c.agent)
		}
	}
	if code, out := p.Do("GET", "/v1/keys", op, nil, nil); code != http.StatusOK || strings.Count(string(out), `"revoked_at"`) != 2 {
		t.Errorf("list = %d %s, want both keys revoked", code, out)
	}
}

func TestKeyOfAnotherServerLandsForAPersonAndReadsOnlyItsOwnLands(t *testing.T) {
	h := newLandHarness(t)
	const url, other, own, theirs = "https://ward.example.test", "native:other", "passed-0001", "land-of-a-person"
	p := h.startWard(wardtest.Opts{NoMirror: true, Env: map[string]string{"WARD_AUDIENCE": url}})
	h.branchFrom(h.seedMain(), "feature/x", "c.txt", "c\n")
	op, server, second, device := h.Token(token.ScopeOperator, ""), wardtest.MustGenerate(t), wardtest.MustGenerate(t), wardtest.MustGenerate(t)
	kid, secondKid, dk := signing.KeyID("sk_", server.Public()), signing.KeyID("sk_", second.Public()), signing.KeyID("dk_", device.Public())
	send := func(name, method, path, tok string, body []byte, want int) string {
		t.Helper()
		code, out := p.Do(method, path, tok, body, nil)
		if code != want {
			t.Errorf("%s: %s %s = %d %s, want %d", name, method, path, code, out, want)
		}
		return string(out)
	}
	for class, k := range map[string][]*signing.Private{"server": {server, second}, "file": {device}} {
		for _, k := range k {
			body, _ := json.Marshal(map[string]any{"principal": "ward-a", "public_key": base64.StdEncoding.EncodeToString(k.Public().Raw()), "class": class, "scopes": []string{"land"}, "repos": []string{h.Repo}})
			send("register", "POST", "/v1/keys", op, body, http.StatusCreated)
		}
	}
	mint := func(k *signing.Private, kid string, change func(*token.Claims)) string {
		c := token.Claims{Scope: token.ScopeLand, Repo: h.Repo, Exp: time.Now().Add(time.Minute).Unix(), Aud: url, OnBehalf: &token.OnBehalf{Principal: "dev@example.test", Label: "bot"}}
		if change != nil {
			change(&c)
		}
		c.Kid = kid
		raw, _ := json.Marshal(c)
		payload := base64.RawURLEncoding.EncodeToString(raw)
		sig, err := k.Sign(token.Context, []byte(payload))
		if err != nil {
			t.Fatal(err)
		}
		return "wd2." + payload + "." + base64.RawURLEncoding.EncodeToString(sig)
	}
	tok := mint(server, kid, nil)
	mine, person := h.landBody("feature/x", map[string]any{"id": own}), h.landBody("feature/x", map[string]any{"id": theirs})
	send("a person lands", "POST", "/v1/lands", h.landToken(h.Repo), person, http.StatusAccepted)
	for _, c := range []struct {
		name, method, path, tok string
		body                    []byte
		want                    int
	}{
		{"land", "POST", "/v1/lands", tok, mine, http.StatusAccepted},
		{"repeat", "POST", "/v1/lands", tok, mine, http.StatusAccepted},
		{"read", "GET", "/v1/lands/" + own, tok, nil, http.StatusOK},
		{"unknown land", "GET", "/v1/lands/nope", tok, nil, http.StatusNotFound},
		{"read the land of a person", "GET", "/v1/lands/" + theirs + "?wait=60&state=queued", tok, nil, http.StatusNotFound},
		{"repeat the land of a person", "POST", "/v1/lands", tok, person, http.StatusConflict},
		{"read the land of a second server", "GET", "/v1/lands/" + own, mint(second, secondKid, nil), nil, http.StatusNotFound},
		{"repeat the land of a second server", "POST", "/v1/lands", mint(second, secondKid, nil), mine, http.StatusConflict},
		{"HEAD of its land", "HEAD", "/v1/lands/" + own, tok, nil, http.StatusUnauthorized},
		{"body of another repository", "POST", "/v1/lands", tok, h.landBody("feature/x", map[string]any{"repo": other}), http.StatusForbidden},
		{"an unlisted repository", "POST", "/v1/lands", mint(server, kid, func(c *token.Claims) { c.Repo = other }), h.landBody("feature/x", map[string]any{"repo": other}), http.StatusUnauthorized},
		{"another audience", "POST", "/v1/lands", mint(server, kid, func(c *token.Claims) { c.Aud = "https://other.example.test" }), mine, http.StatusUnauthorized},
		{"no audience and no person", "POST", "/v1/lands", mint(server, kid, func(c *token.Claims) { c.Aud, c.OnBehalf = "", nil }), mine, http.StatusUnauthorized},
		{"no person", "POST", "/v1/lands", mint(server, kid, func(c *token.Claims) { c.OnBehalf = nil }), mine, http.StatusUnauthorized},
		{"a control character in the label", "POST", "/v1/lands", mint(server, kid, func(c *token.Claims) { c.OnBehalf.Label = "a\nb" }), mine, http.StatusUnauthorized},
		{"scope operator", "POST", "/v1/lands", mint(server, kid, func(c *token.Claims) { c.Scope = token.ScopeOperator }), mine, http.StatusUnauthorized},
		{"ten minutes of life", "POST", "/v1/lands", mint(server, kid, func(c *token.Claims) { c.Exp += 600 }), mine, http.StatusUnauthorized},
		{"device key that names a person", "POST", "/v1/lands", mint(device, dk, nil), mine, http.StatusUnauthorized},
		{"operator key that names a person", "POST", "/v1/lands", mint(h.CallerSK, "c", nil), mine, http.StatusUnauthorized},
		{"list of lands", "GET", "/v1/lands?repo=" + h.Repo, tok, nil, http.StatusUnauthorized},
		{"checks of its land", "GET", "/v1/lands/" + own + "/checks", tok, nil, http.StatusUnauthorized},
		{"list of checks", "GET", "/v1/checks?repo=" + h.Repo, tok, nil, http.StatusUnauthorized},
		{"runner lease", "POST", runnerproto.LeasesPath, tok, []byte("{}"), http.StatusUnauthorized},
		{"key registry", "GET", "/v1/keys", tok, nil, http.StatusUnauthorized},
		{"its own repositories", "PUT", "/v1/keys/" + kid + "/repos", tok, []byte(`{"repos":["native:other"]}`), http.StatusUnauthorized},
		{"token issue", "POST", "/v1/tokens", tok, mine, http.StatusUnauthorized},
		{"audit", "GET", "/v1/audit", tok, nil, http.StatusUnauthorized},
		{"repositories of a device key", "PUT", "/v1/keys/" + dk + "/repos", op, []byte(`{"repos":["native:other"]}`), http.StatusNotFound},
		{"no repositories", "PUT", "/v1/keys/" + kid + "/repos", op, []byte(`{"repos":[]}`), http.StatusBadRequest},
		{"new repositories", "PUT", "/v1/keys/" + kid + "/repos", op, []byte(`{"repos":["native:other"]}`), http.StatusNoContent},
		{"read after the list changed", "GET", "/v1/lands/" + own, tok, nil, http.StatusUnauthorized},
		{"revoke", "DELETE", "/v1/keys/" + secondKid, op, nil, http.StatusNoContent},
		{"land after the revoke", "POST", "/v1/lands", mint(second, secondKid, nil), h.landBody("feature/x", nil), http.StatusUnauthorized},
		{"repositories of a revoked key", "PUT", "/v1/keys/" + secondKid + "/repos", op, []byte(`{"repos":["native:other"]}`), http.StatusNotFound},
	} {
		send(c.name, c.method, c.path, c.tok, c.body, c.want)
	}
	h.awaitLand(p, own, "landed")
	rows := send("audit", "GET", "/v1/audit?kid="+kid, op, nil, http.StatusOK)
	for _, want := range []string{`"principal":"dev@example.test"`, `"device":"` + kid + `"`, `"class":"server"`, `"label":"bot"`} {
		if !strings.Contains(rows, want) {
			t.Errorf("audit of the server key = %s, want %s", rows, want)
		}
	}
}

func TestKeyCommandAddsListsAndRevokesAKey(t *testing.T) {
	h := newLandHarness(t)
	env := map[string]string{"WARD_URL": h.startWard(wardtest.Opts{NoMirror: true}).URL, "WARD_TOKEN": h.Token(token.ScopeOperator, "")}
	pub, serverPub := wardtest.MustGenerate(t).Public(), wardtest.MustGenerate(t).Public()
	kid, serverKid := signing.KeyID("dk_", pub), signing.KeyID("sk_", serverPub)
	add := []string{"add", "--principal", "dev@example.test", "--public-key", "-", "--class", "enclave", "--repo", h.Repo}
	for _, c := range []struct {
		args  []string
		stdin string
		code  int
		out   string
	}{
		{add, "not a key", 1, ""},
		{add, pub.String() + "\n", 0, kid + "\n"},
		{add, pub.String(), 1, ""},
		{[]string{"list"}, "", 0, kid + "  dev@example.test  enclave  land  " + h.Repo + "  active\n"},
		{[]string{"revoke", kid}, "", 0, ""},
		{[]string{"list"}, "", 0, kid + "  dev@example.test  enclave  land  " + h.Repo + "  revoked "},
		{[]string{"add", "--principal", "ward-a", "--public-key", "-", "--class", "server", "--repo", h.Repo}, serverPub.String(), 0, serverKid + "\n"},
		{[]string{"repos", serverKid}, "", 2, ""},
		{[]string{"repos", "--repo", "native:b", kid}, "", 1, ""},
		{[]string{"repos", "--repo", "native:b", "--repo", "native:c", serverKid}, "", 0, ""},
	} {
		var out, errOut bytes.Buffer
		code := runKey(t.Context(), c.args, func(k string) string { return env[k] }, time.Now, strings.NewReader(c.stdin), &out, &errOut)
		if code != c.code || !strings.HasPrefix(out.String(), c.out) || c.out == "" && out.Len() > 0 {
			t.Errorf("ward key %s: exit %d, stdout %q, stderr %q, want exit %d and %q", c.args[0], code, out.String(), errOut.String(), c.code, c.out)
		}
	}
	for _, c := range []struct {
		args []string
		want []string
	}{
		{[]string{"--principal", "c", "--since", "1h"}, []string{"key-repos     " + serverKid + "  replaced  c", "key-add       " + serverKid + "  added     c", "key-revoke    " + kid + "  revoked   c", "key-add       " + kid + "  added     c"}},
		{[]string{"--principal", "c", "--repo", h.Repo}, nil},
	} {
		var out, errOut bytes.Buffer
		code := runAudit(t.Context(), c.args, func(k string) string { return env[k] }, time.Now, &out, &errOut)
		var got []string
		for line := range strings.Lines(out.String()) {
			_, row, _ := strings.Cut(line, "  ")
			got = append(got, strings.TrimSpace(row))
		}
		if code != 0 || !slices.Equal(got, c.want) {
			t.Errorf("ward audit %q: exit %d, rows %q, stderr %q, want %q", c.args, code, got, errOut.String(), c.want)
		}
	}
}
