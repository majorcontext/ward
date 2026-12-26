package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"testing"

	"go.majorcontext.com/ward/internal/token"
	"go.majorcontext.com/ward/internal/wardtest"
)

type listPage struct {
	Items  []json.RawMessage
	Cursor *string
}

func (p *wardProc) list(tok, path string) (int, listPage) {
	p.h.T.Helper()
	code, body := p.Do("GET", path, tok, nil, nil)
	var page listPage
	if code == http.StatusOK {
		if err := json.Unmarshal(body, &page); err != nil || page.Items == nil {
			p.h.T.Fatalf("GET %s: %s is not a list page", path, body)
		}
	}
	return code, page
}

func field(raw json.RawMessage, name string) string {
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	s, _ := m[name].(string)
	return s
}

func fields(items []json.RawMessage, name string) []string {
	out := []string{}
	for _, it := range items {
		out = append(out, field(it, name))
	}
	return out
}

func TestLandListPagesTheLandsOfARepositoryNewestFirstAndFilters(t *testing.T) {
	h := newLandHarness(t)
	p := h.startWard(wardtest.Opts{NoMirror: true})
	base := h.seedMain()
	h.protectMain()
	h.branchFrom(base, "feature/a", "a1.txt", "a\n")
	l1 := h.awaitLand(p, h.postLand(p, "", "feature/a", map[string]any{"delete_branch": true}).ID, "landed")
	l2 := h.awaitLand(p, h.postLand(p, "", "feature/a", nil).ID, "failed")
	h.branchFrom(h.mainTip(), "feature/b", "b1.txt", "b\n")
	l3 := h.awaitLand(p, h.postLand(p, "", "feature/b", nil).ID, "landed")
	tok, repo := h.landToken(h.Repo), url.QueryEscape(h.Repo)

	_, all := p.list(tok, "/v1/lands?repo="+repo)
	if got := fields(all.Items, "id"); !slices.Equal(got, []string{l3.ID, l2.ID, l1.ID}) || all.Cursor != nil {
		t.Fatalf("lands = %v, cursor %v, want newest first and no cursor", got, all.Cursor)
	}
	_, one := p.Do("GET", "/v1/lands/"+l1.ID, tok, nil, nil)
	if string(all.Items[2]) != string(one[:len(one)-1]) && string(all.Items[2])+"\n" != string(one) {
		t.Fatalf("a listed land %s differs from its read %s", all.Items[2], one)
	}
	_, first := p.list(tok, "/v1/lands?limit=2&repo="+repo)
	if first.Cursor == nil {
		t.Fatal("a page that more lands follow has no cursor")
	}
	_, rest := p.list(tok, "/v1/lands?limit=2&repo="+repo+"&cursor="+url.QueryEscape(*first.Cursor))
	if got := append(fields(first.Items, "id"), fields(rest.Items, "id")...); !slices.Equal(got, []string{l3.ID, l2.ID, l1.ID}) || rest.Cursor != nil {
		t.Fatalf("pages = %v, last cursor %v", got, rest.Cursor)
	}
	if _, small := p.list(tok, "/v1/lands?limit=1&repo="+repo+"&cursor="+url.QueryEscape(*first.Cursor)); !slices.Equal(fields(small.Items, "id"), []string{l1.ID}) {
		t.Fatalf("a page of another size after the cursor = %v", fields(small.Items, "id"))
	}
	for query, want := range map[string][]string{"&state=failed": {l2.ID}, "&state=landed&ref=main": {l3.ID, l1.ID}, "&ref=other": {}} {
		if _, page := p.list(tok, "/v1/lands?repo="+repo+query); !slices.Equal(fields(page.Items, "id"), want) {
			t.Errorf("%s: lands = %v, want %v", query, fields(page.Items, "id"), want)
		}
	}
	for name, c := range map[string]struct {
		tok, query string
		want       int
	}{
		"no token":     {"", "repo=" + repo, http.StatusUnauthorized},
		"read token":   {h.Token(token.ScopeRead, h.Repo), "repo=" + repo, http.StatusForbidden},
		"other repo":   {h.landToken("native:other"), "repo=" + repo, http.StatusForbidden},
		"no repo":      {tok, "", http.StatusBadRequest},
		"bad state":    {tok, "repo=" + repo + "&state=done", http.StatusBadRequest},
		"bad cursor":   {tok, "repo=" + repo + "&cursor=x", http.StatusBadRequest},
		"made cursor":  {tok, "repo=" + repo + "&cursor=MQ", http.StatusBadRequest},
		"other filter": {tok, "repo=" + repo + "&state=failed&limit=2&cursor=" + url.QueryEscape(*first.Cursor), http.StatusBadRequest},
		"empty limit":  {tok, "repo=" + repo + "&limit=", http.StatusBadRequest},
		"unknown":      {tok, "repo=" + repo + "&extra=1", http.StatusBadRequest},
		"limit 0":      {tok, "repo=" + repo + "&limit=0", http.StatusBadRequest},
		"limit 1001":   {tok, "repo=" + repo + "&limit=1001", http.StatusBadRequest},
		"wait refused": {tok, "repo=" + repo + "&wait=10", http.StatusBadRequest},
	} {
		if code, _ := p.list(c.tok, "/v1/lands?"+c.query); code != c.want {
			t.Errorf("%s: status = %d, want %d", name, code, c.want)
		}
	}
}

func TestCheckListShowsTheRunsOfALandAndOfAChangeAsTheyMove(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	base := h.seedChecked(`{"checks":[{"name":"unit","run":["make","test"],"timeout_seconds":60},{"name":"lint","run":["make","lint"],"timeout_seconds":60}]}`)
	first, req, queued := h.queueBehindACheck(p, run, base, "b")
	tok, repo := h.landToken(h.Repo), url.QueryEscape(h.Repo)
	runsOf := func(path string) []string {
		t.Helper()
		_, page := p.list(tok, path)
		var out []string
		for _, it := range page.Items {
			out = append(out, field(it, "check")+":"+field(it, "state")+":"+field(it, "status"))
		}
		return out
	}
	if _, page := p.list(tok, "/v1/lands/"+queued[0].ID+"/checks"); len(page.Items) != 0 {
		t.Fatalf("a queued land with no trial lists %d runs", len(page.Items))
	}
	l := h.awaitLand(p, first.ID, "checking")
	if got := runsOf("/v1/lands/" + first.ID + "/checks"); !slices.Contains(got, req.Check.Name+":running:") || len(got) != 2 {
		t.Fatalf("runs while one is leased = %v", got)
	}
	other := run.next()
	p.answer(req, "pass", "ok")
	p.answer(other, "fail", "broken")
	h.awaitLand(p, first.ID, "failed")
	want := []string{other.Check.Name + ":failed:fail", req.Check.Name + ":passed:pass"}
	if got := runsOf("/v1/lands/" + first.ID + "/checks"); !slices.Equal(got, want) {
		t.Fatalf("runs of the land = %v, want %v", got, want)
	}
	byTree := "/v1/checks?repo=" + repo + "&tree=" + l.Tree
	if got := runsOf(byTree + "&base_tree=" + req.BaseTree); !slices.Equal(got, want) {
		t.Fatalf("runs of the change = %v, want %v", got, want)
	}
	_, page := p.list(tok, byTree+"&limit=1")
	if len(page.Items) != 1 || page.Cursor == nil || field(page.Items[0], "request_id") != other.RequestID || field(page.Items[0], "tree") != l.Tree ||
		field(page.Items[0], "summary") != "broken" || field(page.Items[0], "key") != "tree" || field(page.Items[0], "closed_at") == "" {
		t.Fatalf("first page = %s, cursor %v", page.Items, page.Cursor)
	}
	if got := runsOf(byTree + "&base_tree=" + l.Tree); len(got) != 0 {
		t.Fatalf("runs on another base tree = %v", got)
	}
	for name, c := range map[string]struct {
		tok, path string
		want      int
	}{
		"other repo for a land":   {h.landToken("native:other"), "/v1/lands/" + first.ID + "/checks", http.StatusForbidden},
		"unknown land":            {tok, "/v1/lands/nope/checks", http.StatusNotFound},
		"other repo for a change": {h.landToken("native:other"), byTree, http.StatusForbidden},
		"no tree":                 {tok, "/v1/checks?repo=" + repo, http.StatusBadRequest},
		"unknown on a land":       {tok, "/v1/lands/" + first.ID + "/checks?tree=" + l.Tree, http.StatusBadRequest},
		"bad cursor":              {tok, byTree + "&cursor=x", http.StatusBadRequest},
		"cursor of another route": {tok, "/v1/lands/" + first.ID + "/checks?cursor=" + url.QueryEscape(*page.Cursor), http.StatusBadRequest},
		"limit 1001":              {tok, byTree + "&limit=1001", http.StatusBadRequest},
	} {
		if code, _ := p.list(c.tok, c.path); code != c.want {
			t.Errorf("%s: status = %d, want %d", name, code, c.want)
		}
	}
}
