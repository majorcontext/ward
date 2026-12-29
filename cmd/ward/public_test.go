package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"go.majorcontext.com/ward/internal/token"
	"go.majorcontext.com/ward/internal/wardtest"
	"go.majorcontext.com/ward/runnerproto"
)

func keysOf(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	slices.Sort(ks)
	return strings.Join(ks, " ")
}

func TestAPublicReaderSeesOnlyTheListedPartsOfALand(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	const secret = "a-text-of-the-check"
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run, Env: map[string]string{
		"WARD_PUBLIC_LANDS": `[{"repo":"` + h.Repo + `","refs":["main"],"checks":["unit"]},{"repo":"native:other","refs":["main"],"checks":["unit"]}]`}})
	base := h.seedChecked(`{"checks":[{"name":"unit","run":["true"],"timeout_seconds":60},{"name":"hidden","run":["true"],"timeout_seconds":60}]}`)
	h.Push("other", base, false)
	h.branchFrom(base, "feature/secret-name", "b.txt", "b\n")
	h.branchFrom(base, "feature/same-tree", "b.txt", "b\n")
	before := time.Now().Add(-time.Second)
	l := h.awaitLand(p, h.postLand(p, "main", "feature/secret-name", nil).ID, "checking")
	first, second := run.next(), run.next()
	if first.Check.Name == "hidden" {
		first, second = second, first
	}
	p.answer(second, "pass", secret)
	p.answer(first, "fail", secret)
	h.awaitLand(p, l.ID, "failed")
	same := h.awaitLand(p, h.postLand(p, "other", "feature/same-tree", nil).ID, "checking")
	reader := h.Token(token.ScopeLandsRead, h.Repo)

	code, body := p.Do("GET", "/v1/lands/"+l.ID, reader, nil, nil)
	if want := "checks commits created_at ended_at error fast_forward id ref repo state tip"; code != http.StatusOK || keysOf(t, body) != want {
		t.Fatalf("land = %d %s, want the fields %s", code, body, want)
	}
	var got struct {
		CreatedAt time.Time `json:"created_at"`
		EndedAt   time.Time `json:"ended_at"`
		Checks    []json.RawMessage
		Error     json.RawMessage
	}
	if err := json.Unmarshal(body, &got); err != nil || got.CreatedAt.Before(before) || got.EndedAt.Before(got.CreatedAt) || string(got.Error) != `{"code":"check_failed"}` ||
		len(got.Checks) != 1 || keysOf(t, got.Checks[0]) != "name request_id state" || !strings.Contains(string(got.Checks[0]), `"unit"`) {
		t.Fatalf("land = %s, %v", body, err)
	}
	var named []struct {
		RequestID string `json:"request_id"`
	}
	if raw, _ := json.Marshal(got.Checks); json.Unmarshal(raw, &named) != nil || named[0].RequestID != first.RequestID {
		t.Fatalf("checks = %s, want the request %s", got.Checks, first.RequestID)
	}
	_, list := p.Do("GET", "/v1/lands?repo="+h.Repo, reader, nil, nil)
	_, runs := p.Do("GET", "/v1/lands/"+l.ID+"/checks", reader, nil, nil)
	var page struct{ Items []json.RawMessage }
	if json.Unmarshal(runs, &page) != nil || !strings.Contains(string(runs), `"`+first.RequestID+`"`) || same.Tree != l.Tree || len(page.Items) != 1 || keysOf(t, page.Items[0]) != "accepted_at check closed_at output_available request_id state status" {
		t.Fatalf("runs = %s", runs)
	}
	if json.Unmarshal(list, &page) != nil || len(page.Items) != 1 || !strings.Contains(string(list), l.ID) {
		t.Fatalf("list = %s, want the land onto main alone", list)
	}
	for _, out := range [][]byte{body, list, runs} {
		for _, no := range []string{secret, "secret-name", "hidden", l.Tree, wardtest.RunnerEnv, same.ID, "generation"} {
			if strings.Contains(string(out), no) {
				t.Errorf("%s holds %q", out, no)
			}
		}
	}

	want := ""
	for _, path := range []string{"/v1/lands/nope", "/v1/lands/nope/checks", "/v1/lands/" + same.ID, "/v1/lands/" + same.ID + "/checks", "/v1/lands?repo=native:unlisted"} {
		code, out := p.Do("GET", path, reader, nil, nil)
		if want == "" {
			want = string(out)
		}
		if code != http.StatusNotFound || string(out) != want {
			t.Errorf("GET %s = %d %s, want 404 %s", path, code, out, want)
		}
	}
	for _, repo := range []string{"native:other", "native:unlisted"} {
		for _, path := range []string{"/v1/lands/" + l.ID, "/v1/lands/" + l.ID + "/checks", "/v1/lands?repo=native:unlisted", "/v1/lands?repo=" + h.Repo} {
			if code, out := p.Do("GET", path, h.Token(token.ScopeLandsRead, repo), nil, nil); code != http.StatusNotFound || string(out) != want {
				t.Errorf("GET %s for %s = %d %s", path, repo, code, out)
			}
		}
	}
	if _, out := p.Do("GET", "/v1/lands?ref=other&repo="+h.Repo, reader, nil, nil); strings.TrimSpace(string(out)) != `{"items":[]}` {
		t.Errorf("list of a ref that is not public = %s", out)
	}
	for _, path := range []string{"/v1/lands/" + l.ID + "?wait=1", "/v1/lands/" + l.ID + "/checks?limit=1", "/v1/lands?state=failed&repo=" + h.Repo, "/v1/lands?limit=101&repo=" + h.Repo, "/v1/lands?wait=1&repo=" + h.Repo, "/v1/lands?x=1&repo=" + h.Repo, "/v1/lands?cursor=x&repo=" + h.Repo, "/v1/lands"} {
		if code, out := p.Do("GET", path, reader, nil, nil); code != http.StatusBadRequest {
			t.Errorf("GET %s = %d %s, want 400", path, code, out)
		}
	}
	for _, r := range []string{"POST /v1/lands", "DELETE /v1/lands/" + l.ID, "GET /v1/checks?repo=" + h.Repo + "&tree=" + l.Tree, "GET /v1/mirrors", "GET /v1/mirrors/m", "POST /v1/mirrors/m/reconcile", "POST /v1/mirrors/reset",
		"POST /v1/results", "POST /v1/tokens", "GET /v1/tokens", "DELETE /v1/tokens/x", "POST /v1/keys", "GET /v1/keys", "PUT /v1/keys/x/repos", "DELETE /v1/keys/x", "GET /v1/audit",
		"POST " + runnerproto.LeasesPath, "POST " + runnerproto.RenewPath("x"), "POST " + runnerproto.GrantPath("x")} {
		method, path, _ := strings.Cut(r, " ")
		var in []byte
		if method == "POST" {
			in = h.landBody("feature/same-tree", nil)
		}
		if code, out := p.Do(method, path, reader, in, nil); code != http.StatusForbidden && code != http.StatusUnauthorized {
			t.Errorf("%s = %d %s, want a refusal", r, code, out)
		}
	}
}

func TestAPublicListPagesByItemAndSaysHowLongItHolds(t *testing.T) {
	h := newLandHarness(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Env: map[string]string{"WARD_PUBLIC_LANDS": `[{"repo":"` + h.Repo + `","refs":["main"]}]`}})
	base := h.seedMain()
	var ids []string
	for _, n := range []string{"a", "b", "c"} {
		h.branchFrom(base, "feature/"+n, n+".txt", n)
		ids = append(ids, h.awaitLand(p, h.postLand(p, "main", "feature/"+n, nil).ID, "landed").ID)
	}
	reader, seen, cursor := h.Token(token.ScopeLandsRead, h.Repo), []string{}, ""
	for range ids {
		_, body := p.Do("GET", "/v1/lands?limit=1&repo="+h.Repo+cursor, reader, nil, nil)
		var page struct {
			Items  []struct{ ID, Tip string }
			Cursor string
		}
		if err := json.Unmarshal(body, &page); err != nil || len(page.Items) != 1 || page.Items[0].Tip == "" {
			t.Fatalf("page = %s, %v", body, err)
		}
		seen = append(seen, page.Items[0].ID)
		raw, _ := base64.RawURLEncoding.DecodeString(page.Cursor)
		if page.Cursor != "" {
			if code, out := p.Do("GET", "/v1/lands?ref=main&repo="+h.Repo+"&cursor="+page.Cursor, reader, nil, nil); code != http.StatusBadRequest {
				t.Errorf("the cursor of another selection = %d %s", code, out)
			}
		}
		if page.Cursor != "" && !strings.HasSuffix(string(raw), "."+page.Items[0].ID) {
			t.Errorf("cursor %q does not name the last item", raw)
		}
		cursor = "&cursor=" + page.Cursor
	}
	slices.Reverse(seen)
	if !slices.Equal(seen, ids) || cursor != "&cursor=" {
		t.Fatalf("pages gave %v with the cursor %q after them, want %v", seen, cursor, ids)
	}
	for path, want := range map[string]string{"/v1/lands?repo=" + h.Repo: "private, max-age=10", "/v1/lands/" + ids[0]: "private, max-age=300", "/v1/lands/" + ids[0] + "/checks": "private, max-age=10", "/v1/lands/nope": "private, max-age=10"} {
		req, _ := http.NewRequestWithContext(t.Context(), "GET", p.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+reader)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if got := resp.Header.Get("Cache-Control"); got != want || resp.Header.Get("Vary") != "Authorization" {
			t.Errorf("%s: Cache-Control %q, Vary %q, want %q", path, got, resp.Header.Get("Vary"), want)
		}
	}
}
