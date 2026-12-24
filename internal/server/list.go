package server

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.majorcontext.com/ward/internal/check"
	"go.majorcontext.com/ward/internal/land"
	"go.majorcontext.com/ward/wardapi"
)

const (
	listLimit    = 100
	maxListLimit = 1000
)

type scope string

func knownParams(w http.ResponseWriter, r *http.Request, names ...string) bool {
	for k := range r.URL.Query() {
		if k != "wait" && k != "limit" && k != "cursor" && !slices.Contains(names, k) {
			writeError(w, codeInvalidBody, "unknown query parameter "+strconv.Quote(k))
			return false
		}
	}
	return true
}

func listScope(parts ...string) scope {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return scope(hex.EncodeToString(sum[:8]))
}

func (s scope) cursor(seq int64) string {
	return base64.RawURLEncoding.EncodeToString([]byte("v1." + string(s) + "." + strconv.FormatInt(seq, 10)))
}

func (s scope) page(w http.ResponseWriter, r *http.Request) (before int64, n int, ok bool) {
	q := r.URL.Query()
	if q.Has("wait") {
		writeError(w, codeInvalidBody, "a list has no wait: read one land with wait to follow it")
		return 0, 0, false
	}
	n = listLimit
	if q.Has("limit") {
		l, err := strconv.Atoi(q.Get("limit"))
		if err != nil || l < 1 || l > maxListLimit {
			writeError(w, codeInvalidBody, "limit must be 1 to 1000")
			return 0, 0, false
		}
		n = l
	}
	if q.Has("cursor") {
		v := q.Get("cursor")
		raw, err := base64.RawURLEncoding.DecodeString(v)
		text, found := strings.CutPrefix(string(raw), "v1."+string(s)+".")
		seq, perr := strconv.ParseInt(text, 10, 64)
		if err != nil || !found || perr != nil || seq <= 0 || s.cursor(seq) != v {
			writeError(w, codeInvalidBody, "the cursor is not one that this route answered")
			return 0, 0, false
		}
		before = seq
	}
	return before, n, true
}

func (s *Server) listLands(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	repo := q.Get("repo")
	if repo == "" {
		writeError(w, codeInvalidBody, "repo is required")
		return
	}
	c, ok := s.landClaims(w, r, s.d.Human, func() string { return repo })
	if !ok {
		return
	}
	state := land.State(q.Get("state"))
	if !knownParams(w, r, "repo", "ref", "state") {
		return
	}
	if c.Repo != repo {
		writeError(w, codeForbidden, "forbidden")
		return
	}
	switch state {
	case "", land.Queued, land.Checking, land.Landing, land.Landed, land.Failed:
	default:
		writeError(w, codeInvalidBody, "state is queued, checking, landing, landed or failed")
		return
	}
	sc := listScope("lands", repo, q.Get("ref"), string(state))
	before, n, ok := sc.page(w, r)
	if !ok {
		return
	}
	got, err := s.d.Land.List(r.Context(), land.ListFilter{Repo: repo, Ref: q.Get("ref"), State: state}, before, n+1)
	if err != nil {
		s.d.Logger.Error("list lands", "error", err.Error())
		writeError(w, codeInternal, "internal error")
		return
	}
	out := wardapi.LandList{Items: []wardapi.Land{}}
	if len(got) > n {
		got, out.Cursor = got[:n], sc.cursor(got[n-1].Seq)
	}
	for _, l := range got {
		out.Items = append(out.Items, viewOf(l.Land))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) listLandChecks(w http.ResponseWriter, r *http.Request) {
	var l land.Land
	var found, read bool
	var err error
	load := func() {
		if !read {
			read = true
			l, found, err = s.d.Land.Get(r.Context(), r.PathValue("id"), 0, "")
		}
	}
	c, ok := s.landClaims(w, r, s.d.Human, func() string {
		if load(); err != nil || !found {
			return ""
		}
		return l.Repo
	})
	if !ok {
		return
	}
	load()
	if !knownParams(w, r) {
		return
	}
	switch {
	case err != nil:
		s.d.Logger.Error("read land", "error", err.Error())
		writeError(w, codeInternal, "internal error")
	case !found:
		writeError(w, codeNotFound, "not found")
	case l.Repo != c.Repo:
		writeError(w, codeForbidden, "forbidden")
	case l.Tree == "":
		if _, _, ok := listScope("land", l.ID).page(w, r); ok {
			writeJSON(w, http.StatusOK, wardapi.CheckRunList{Items: []wardapi.CheckRun{}})
		}
	default:
		s.writeRuns(w, r, listScope(append([]string{"land", l.ID}, l.Trees()...)...), check.RunFilter{Repo: l.Repo, Trees: l.Trees()})
	}
}

func (s *Server) listChecks(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	repo := q.Get("repo")
	if repo == "" {
		writeError(w, codeInvalidBody, "repo is required")
		return
	}
	c, ok := s.landClaims(w, r, s.d.Human, func() string { return repo })
	if !ok {
		return
	}
	tree := q.Get("tree")
	f := check.RunFilter{Repo: repo, Trees: []string{tree}, BaseTree: q.Get("base_tree")}
	if !knownParams(w, r, "repo", "tree", "base_tree") {
		return
	}
	switch {
	case !validCommit(tree) || f.BaseTree != "" && !validCommit(f.BaseTree):
		writeError(w, codeInvalidBody, "tree is a 40-digit tree ID, and base_tree is one when it is set")
	case c.Repo != repo:
		writeError(w, codeForbidden, "forbidden")
	default:
		s.writeRuns(w, r, listScope("checks", f.Repo, tree, f.BaseTree), f)
	}
}

func (s *Server) writeRuns(w http.ResponseWriter, r *http.Request, sc scope, f check.RunFilter) {
	before, n, ok := sc.page(w, r)
	if !ok {
		return
	}
	got, err := s.d.Checks.Runs(r.Context(), f, before, n+1)
	if err != nil {
		s.d.Logger.Error("list check runs", "error", err.Error())
		writeError(w, codeInternal, "internal error")
		return
	}
	out := wardapi.CheckRunList{Items: []wardapi.CheckRun{}}
	if len(got) > n {
		got, out.Cursor = got[:n], sc.cursor(got[n-1].Seq)
	}
	for _, run := range got {
		out.Items = append(out.Items, viewOfRun(run))
	}
	writeJSON(w, http.StatusOK, out)
}

func viewOfRun(run check.Run) wardapi.CheckRun {
	at := func(t time.Time) string {
		if t.IsZero() {
			return ""
		}
		return t.UTC().Format(time.RFC3339)
	}
	req := run.Request
	v := wardapi.CheckRun{RequestID: req.ID, Check: req.Check.Name, Key: "tree", Tree: req.Tree, Commit: req.Commit, Base: req.Base,
		BaseTree: req.BaseTree, Env: req.Env, AcceptedAt: at(req.AcceptedAt), ClosedAt: at(run.ClosedAt)}
	if req.Check.Key != "" {
		v.Key = req.Check.Key
	}
	switch {
	case req.Open && run.Leased:
		v.State = "running"
	case req.Open:
		v.State = "queued"
	case run.Result == nil:
		v.State = "replaced"
	case run.Result.Status == check.StatusPass:
		v.State = "passed"
	default:
		v.State = "failed"
	}
	if run.Result != nil {
		v.Status, v.Summary, v.LogURL = string(run.Result.Status), run.Result.Summary, run.Result.LogURL
	}
	return v
}
