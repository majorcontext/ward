package server

import (
	"bytes"
	"encoding/base64"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.majorcontext.com/ward/internal/check"
	"go.majorcontext.com/ward/internal/land"
	"go.majorcontext.com/ward/internal/token"
	"go.majorcontext.com/ward/wardapi"
)

const (
	publicReaders = 4
	// publicWriters bounds the answers over smallAnswer that wait in memory for callers that read slowly.
	publicWriters  = 16
	smallAnswer    = 64 << 10
	writeTime      = 30 * time.Second
	publicLimit    = 50
	maxPublicLimit = 100
	openAge        = "private, max-age=10"
	endedAge       = "private, max-age=300"
	noAge          = "private, no-store"
)

// heldAnswer keeps an answer until the reader gives its place back, so a caller that reads slowly holds no place.
type heldAnswer struct {
	http.ResponseWriter
	code int
	age  string
	body bytes.Buffer
}

func (h *heldAnswer) WriteHeader(code int) { h.code = code }

func (h *heldAnswer) Write(b []byte) (int, error) { return h.body.Write(b) }

// publicOr answers a request with the scope lands:read by view, and every other request by next. view gets the zero value
// for a repository that has no public lands.
func (s *Server) publicOr(next http.HandlerFunc, view func(*heldAnswer, *http.Request, land.Public)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := s.bearer.Authenticate(r, "")
		if err != nil || c.Scope != token.ScopeLandsRead {
			next(w, r)
			return
		}
		w.Header().Set("Vary", "Authorization")
		w.Header().Set("Cache-Control", noAge)
		select {
		case s.readers <- struct{}{}:
		default:
			tooMany(w)
			return
		}
		h := &heldAnswer{ResponseWriter: w, code: http.StatusOK, age: openAge}
		func() {
			defer func() { <-s.readers }()
			view(h, r, s.d.Public[c.Repo])
		}()
		if h.body.Len() > smallAnswer {
			select {
			case s.writers <- struct{}{}:
				defer func() { <-s.writers }()
			default:
				tooMany(w)
				return
			}
			rc := http.NewResponseController(w)
			if err := rc.SetWriteDeadline(time.Now().Add(writeTime)); err == nil {
				defer func() { _ = rc.SetWriteDeadline(time.Time{}) }()
			}
		}
		if h.code < http.StatusInternalServerError {
			w.Header().Set("Cache-Control", h.age)
		}
		w.WriteHeader(h.code)
		_, _ = w.Write(h.body.Bytes())
	}
}

func tooMany(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	writeError(w, wardapi.CodeTooManyRequests, "too many requests with this scope run at this time")
}

func (s *Server) publicFailure(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() == nil {
		s.d.Logger.Error("read public lands", "error", err.Error())
	}
	writeError(w, codeInternal, "internal error")
}

// publicLand returns the land that the path names. For every land that pub does not show, it writes the same 404.
func (s *Server) publicLand(w http.ResponseWriter, r *http.Request, pub land.Public) (land.Land, bool) {
	l, ok, err := s.d.Land.Get(r.Context(), r.PathValue("id"), 0, "")
	switch {
	case err != nil:
		s.publicFailure(w, r, err)
	case !ok || pub.Repo == "" || l.Repo != pub.Repo || !slices.Contains(pub.Refs, l.Ref):
		writeError(w, codeNotFound, "not found")
	default:
		return l, true
	}
	return land.Land{}, false
}

func (s *Server) getPublicLand(w *heldAnswer, r *http.Request, pub land.Public) {
	if len(r.URL.Query()) > 0 {
		writeError(w, codeInvalidBody, "the route takes no query parameter with this scope")
		return
	}
	l, ok := s.publicLand(w, r, pub)
	if !ok {
		return
	}
	if l.State.Ended() {
		w.age = endedAge
	}
	writeJSON(w, http.StatusOK, publicViewOf(l, pub.Checks))
}

// publicPage reads limit and cursor. The cursor names the last item of a page and not its sequence number, because a
// number counts the items of all repositories.
func (s scope) publicPage(w http.ResponseWriter, r *http.Request) (after string, n int, ok bool) {
	q := r.URL.Query()
	n = publicLimit
	if q.Has("wait") {
		writeError(w, codeInvalidBody, "a list has no wait")
		return "", 0, false
	}
	if q.Has("limit") {
		l, err := strconv.Atoi(q.Get("limit"))
		if err != nil || l < 1 || l > maxPublicLimit {
			writeError(w, codeInvalidBody, "limit must be 1 to 100")
			return "", 0, false
		}
		n = l
	}
	if q.Has("cursor") {
		raw, err := base64.RawURLEncoding.DecodeString(q.Get("cursor"))
		text, found := strings.CutPrefix(string(raw), "p1."+string(s)+".")
		if err != nil || !found || text == "" {
			writeError(w, codeInvalidBody, "the cursor is not one that this route answered")
			return "", 0, false
		}
		after = text
	}
	return after, n, true
}

func (s scope) publicCursor(id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte("p1." + string(s) + "." + id))
}

func (s *Server) listPublicLands(w *heldAnswer, r *http.Request, pub land.Public) {
	q := r.URL.Query()
	repo, ref := q.Get("repo"), q.Get("ref")
	if repo == "" {
		writeError(w, codeInvalidBody, "repo is required")
		return
	}
	if !knownParams(w, r, "repo", "ref") {
		return
	}
	sc := listScope("public lands", repo, ref)
	after, n, ok := sc.publicPage(w, r)
	if !ok {
		return
	}
	if repo != pub.Repo {
		writeError(w, codeNotFound, "not found")
		return
	}
	got, err := s.d.Land.List(r.Context(), land.ListFilter{Repo: repo, Ref: ref, Refs: pub.Refs, After: after}, 0, n+1)
	if err != nil {
		s.publicFailure(w, r, err)
		return
	}
	out := wardapi.PublicLandList{Items: []wardapi.PublicLand{}}
	if len(got) > n {
		got, out.Cursor = got[:n], sc.publicCursor(got[n-1].Land.ID)
	}
	for _, l := range got {
		out.Items = append(out.Items, publicViewOf(l.Land, pub.Checks))
	}
	writeJSON(w, http.StatusOK, out)
}

// namedRuns returns only the runs that the land names. Another land can check the same tree onto a ref that is not public.
func (s *Server) namedRuns(r *http.Request, l land.Land, pub land.Public) ([]check.Run, error) {
	var ids []string
	for _, c := range l.Checks {
		if c.RequestID != "" && slices.Contains(pub.Checks, c.Name) {
			ids = append(ids, c.RequestID)
		}
	}
	return s.d.Checks.Runs(r.Context(), check.RunFilter{Repo: l.Repo, IDs: ids}, 0, len(ids))
}

func (s *Server) listPublicChecks(w *heldAnswer, r *http.Request, pub land.Public) {
	if len(r.URL.Query()) > 0 {
		writeError(w, codeInvalidBody, "the route takes no query parameter with this scope")
		return
	}
	l, ok := s.publicLand(w, r, pub)
	if !ok {
		return
	}
	runs, err := s.namedRuns(r, l, pub)
	if err != nil {
		s.publicFailure(w, r, err)
		return
	}
	out := wardapi.PublicCheckRunList{Items: []wardapi.PublicCheckRun{}}
	for _, run := range runs {
		v, stored := viewOfRun(run), false
		if s.d.Outputs != nil && showsOutput(pub, l, run) {
			if stored, err = s.d.Outputs.Has(r.Context(), v.RequestID); err != nil {
				s.publicFailure(w, r, err)
				return
			}
		}
		out.Items = append(out.Items, wardapi.PublicCheckRun{OutputAvailable: stored, RequestID: v.RequestID, Check: v.Check, State: v.State, Status: v.Status, AcceptedAt: v.AcceptedAt, ClosedAt: v.ClosedAt})
	}
	writeJSON(w, http.StatusOK, out)
}

func publicViewOf(l land.Land, checks []string) wardapi.PublicLand {
	v := wardapi.PublicLand{ID: l.ID, Repo: l.Repo, Ref: l.Ref, State: l.State, CreatedAt: at(l.CreatedAt), EndedAt: at(l.EndedAt),
		Checks: []wardapi.PublicCheck{}, Commits: []wardapi.PublicCommit{}}
	for _, c := range l.Checks {
		if slices.Contains(checks, c.Name) {
			v.Checks = append(v.Checks, wardapi.PublicCheck{Name: c.Name, State: c.State, Until: c.Until, RequestID: c.RequestID, Reused: c.Reused})
		}
	}
	if l.State == land.Landed {
		v.Tip, v.FastForward = l.Tip, l.FastForward
		for _, c := range l.Commits {
			v.Commits = append(v.Commits, wardapi.PublicCommit{New: c.New})
		}
	}
	if l.Error != nil {
		v.Error = &wardapi.PublicError{Code: l.Error.Code}
		if l.Error.Code == land.CodeKeyRevoked {
			v.Error.Code = land.CodeCanceled
		}
	}
	return v
}
