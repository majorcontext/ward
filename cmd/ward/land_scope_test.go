package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"go.majorcontext.com/motte/grant"

	"go.majorcontext.com/ward/internal/wardtest"
)

// scopedMotte stands before a motte. It refuses a grant whose scope the key of ward lacks, as motte does. When newer, it
// takes a read grant for the entry and the protected refs of the repository of the grant, which the motte behind it does not.
type scopedMotte struct {
	*front
	newer bool

	mu     sync.Mutex
	scopes []grant.Scope
	// asked holds the scope of each request for the entry and the protected refs. last is the only scope that is left once ward asks for the protected refs.
	entry, protected []grant.Scope
	last             []grant.Scope
}

func newScopedMotte(h *harness, newer bool, scopes, last []grant.Scope) *scopedMotte {
	m := &scopedMotte{front: newFront(h.T), newer: newer, scopes: scopes, last: last}
	m.at(h.Motte.URL)
	refuse := func(w http.ResponseWriter, status int, code, message string) bool {
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"error":{"code":%q,"message":%q}}`, code, message)
		return true
	}
	gate := func(w http.ResponseWriter, r *http.Request) bool {
		c := wardtest.SeenGrant{Method: r.Method, Path: r.URL.Path, Token: strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")}.Claims(h.T)
		name, isRepo := strings.CutPrefix(r.URL.EscapedPath(), "/v1/repos/")
		name, isRefs := strings.CutSuffix(name, "/protected-refs")
		m.mu.Lock()
		defer m.mu.Unlock()
		read := r.Method == http.MethodGet && isRepo && (isRefs || !strings.Contains(name, "/"))
		switch {
		case read && isRefs:
			m.protected = append(m.protected, c.Scope)
			if m.last != nil {
				m.scopes = m.last
			}
		case read:
			m.entry, name = append(m.entry, c.Scope), "native:"+name
		}
		if !slices.Contains(m.scopes, c.Scope) {
			return refuse(w, http.StatusUnauthorized, "unauthorized", "unauthorized")
		}
		if read && m.newer && c.Scope == grant.ScopeRead {
			if repo, _ := url.PathUnescape(name); repo != c.Repo {
				return refuse(w, http.StatusForbidden, "vcs_repo_forbidden", "the repository is not readable")
			}
			r.Header.Set("Authorization", "Bearer "+h.Motte.OperatorGrant(h.T))
		}
		return false
	}
	m.gate.Store(&gate)
	return m
}

func TestLandNeedsOperatorAtMotteOnlyForAnOlderMotte(t *testing.T) {
	t.Parallel()
	read, op, merge := grant.ScopeRead, grant.ScopeOperator, grant.ScopeMerge
	first, both := "[read]", "[read operator]"
	for name, c := range map[string]struct {
		newer            bool
		scopes, last     []grant.Scope
		repo             string
		want             int
		deleted          bool
		entry, protected string
	}{
		"new motte with read":                  {true, []grant.Scope{read, merge}, nil, "", 202, true, first, first},
		"old motte with operator":              {false, []grant.Scope{read, op, merge}, nil, "", 202, true, both, both},
		"old motte without operator":           {false, []grant.Scope{read, merge}, nil, "", 503, false, both, "[]"},
		"operator taken away during a land":    {false, []grant.Scope{read, op, merge}, []grant.Scope{read, merge}, "", 202, false, both, both},
		"deleted repository at a new motte":    {true, []grant.Scope{read, merge}, nil, "deleted", 202, false, first, "[]"},
		"deleted repository at an old motte":   {false, []grant.Scope{read, op, merge}, nil, "deleted", 202, false, both, "[]"},
		"unknown repository at a new motte":    {true, []grant.Scope{read, merge}, nil, "unknown", 202, false, first, "[]"},
		"unknown repository at an older motte": {false, []grant.Scope{read, op, merge}, nil, "unknown", 202, false, both, "[]"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newLandHarness(t)
			h.branchFrom(h.seedMain(), "feature/x", "c.txt", "c\n")
			m := newScopedMotte(h, c.newer, c.scopes, c.last)
			p := h.startWard(wardtest.Opts{NoMirror: true, Env: map[string]string{"WARD_MOTTE_URL": m.URL, "WARD_HOMES": homesOf(h, "east", "https://east.example.test", wardtest.MustGenerate(t))}})
			body := h.landBody("feature/x", map[string]any{"delete_branch": true})
			switch c.repo {
			case "deleted":
				_, err := h.OperatorClient().DeleteRepo(t.Context(), h.RepoPath)
				must(t, err)
			case "unknown":
				repo := "native:repo_" + strings.Repeat("A", 26)
				body, h.Repo = []byte(strings.Replace(string(body), h.Repo, repo, 1)), repo
			}
			code, out := p.Do("POST", "/v1/lands", h.landToken(h.Repo), body, map[string]string{})
			if code != c.want {
				t.Fatalf("land = %d %s, want %d", code, out, c.want)
			}
			if code == 503 && (!strings.Contains(string(out), `"refused":true`) || !strings.Contains(string(out), "an operator must update motte, or give the key of ward the scope operator")) {
				t.Errorf("answer = %s", out)
			}
			if code == 202 && c.repo == "" {
				var l landState
				must(t, json.Unmarshal(out, &l))
				if got := h.awaitLand(p, l.ID, "landed"); got.BranchDeleted != c.deleted {
					t.Errorf("branch deleted = %v, want %v", got.BranchDeleted, c.deleted)
				}
			}
			m.mu.Lock()
			defer m.mu.Unlock()
			if fmt.Sprint(m.entry) != c.entry || fmt.Sprint(m.protected) != c.protected {
				t.Errorf("ward asked for the entry with %v and for the protected refs with %v, want %s and %s", m.entry, m.protected, c.entry, c.protected)
			}
		})
	}
}
