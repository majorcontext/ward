package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"go.majorcontext.com/motte/api"

	"go.majorcontext.com/ward/internal/home"
	"go.majorcontext.com/ward/internal/identity"
	"go.majorcontext.com/ward/internal/land"
	"go.majorcontext.com/ward/internal/token"
	"go.majorcontext.com/ward/wardapi"
)

const maxLandBody = 64 << 10

type landRequest = wardapi.LandRequest

func viewOf(l land.Land) wardapi.Land {
	v := wardapi.Land{ID: l.ID, Repo: l.Repo, Ref: l.Ref, Branch: l.Branch, State: l.State, Tree: l.Tree, Checks: l.Checks, Tip: l.Tip,
		Generation: l.Generation, FastForward: l.FastForward, Commits: l.Commits, BranchDeleted: l.BranchDeleted, Error: l.Error}
	if v.Checks == nil {
		v.Checks = []wardapi.LandCheck{}
	}
	if v.Commits == nil {
		v.Commits = []api.LandedCommit{}
	}
	return v
}

// writeLand adds the number of lands before a queued land. The land goes on without the number, so a failed count leaves it out.
func (s *Server) writeLand(w http.ResponseWriter, r *http.Request, status int, l land.Land) {
	v := viewOf(l)
	if l.State == land.Queued {
		if n, err := s.d.Land.Before(r.Context(), l); err == nil {
			v.LandsBefore = &n
		} else if r.Context().Err() == nil {
			s.d.Logger.Error("count the lands before a land", "land", l.ID, "error", err.Error())
		}
	}
	writeJSON(w, status, v)
}

// landClaims returns the claims of a land token, or those that person gives for the repository that repo names, or
// writes the refusal and returns false. repo runs only when person is tried.
func (s *Server) landClaims(w http.ResponseWriter, r *http.Request, person identity.Authenticator, repo func() string) (token.Claims, bool) {
	c, err := s.bearer.Authenticate(r, "")
	if err != nil && person != nil {
		if p, perr := person.Authenticate(r, repo()); perr == nil {
			c, err = p, nil
		}
	}
	switch {
	case err != nil:
		s.unauthorized(w, err)
	case c.Scope != token.ScopeLand && c.Scope != token.ScopeLandReserved:
		writeError(w, codeForbidden, "forbidden")
	default:
		return c, true
	}
	return c, false
}

// starterClaims is landClaims for the two routes that the key of another server may use.
func (s *Server) starterClaims(w http.ResponseWriter, r *http.Request, person identity.Authenticator, repo func() string) (token.Claims, bool) {
	if s.d.Servers != nil {
		if c, err := s.d.Servers.Authenticate(r, ""); err == nil {
			return c, true
		}
	}
	return s.landClaims(w, r, person, repo)
}

// ownerOf names what the limit of open lands counts for. The kind keeps a person apart from a key that has the same text.
func ownerOf(c token.Claims) string {
	switch {
	case c.Actor.Device != "":
		return "device:" + c.Actor.Device
	case c.Kid != "":
		return "key:" + c.Kid
	}
	return "person:" + c.Subject
}

func (s *Server) land(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") == "" && (s.d.HumanHeader == "" || r.Header.Get(s.d.HumanHeader) == "") {
		// On HTTP/1, the server reads the rest of the body before it sends an answer without this header. On HTTP/2, the header
		// would end the connection for the other requests on it.
		if r.ProtoMajor == 1 {
			w.Header().Set("Connection", "close")
		}
		writeError(w, codeUnauthorized, "unauthorized")
		return
	}
	var req landRequest
	var bodyErr error
	loaded := false
	load := func() {
		if loaded {
			return
		}
		loaded = true
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxLandBody))
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.DisallowUnknownFields()
		if bodyErr = dec.Decode(&req); err != nil {
			bodyErr = err
		}
	}
	c, ok := s.starterClaims(w, r, s.lander, func() string { load(); return req.Repo })
	if !ok {
		return
	}
	load()
	if bodyErr != nil || req.Repo == "" || req.Branch == "" || req.Base != "" && !validCommit(req.Base) || req.Head != "" && !validCommit(req.Head) {
		writeError(w, codeInvalidBody, "the body needs repo and branch, and base and head are each a 40-digit commit ID when they are set")
		return
	}
	if c.Scope == token.ScopeLandReserved && req.Head == "" {
		writeError(w, codeInvalidBody, "a land with the scope land:reserved needs head, the commit of the branch")
		return
	}
	if req.Repo != c.Repo {
		writeError(w, codeForbidden, "forbidden")
		return
	}
	if req.Ref == "" {
		req.Ref = "main"
	}
	if !land.ValidBranch(req.Branch) || !land.ValidRef(req.Ref) {
		writeError(w, codeInvalidBody, "ref is a stored ref name, and branch is a branch name without refs/, both of at most 255 bytes")
		return
	}
	if len(c.Subject) > maxPrincipal || strings.ContainsFunc(c.Subject, unicode.IsControl) {
		writeError(w, codeInvalidBody, "the subject of the token is longer than 256 bytes or holds a control character")
		return
	}
	if !validLandID(req.ID) {
		writeError(w, codeInvalidBody, "id is 8 to 48 characters of a-z, A-Z, 0-9, _ and -, and begins with a letter or a digit")
		return
	}
	asked := land.Request{ID: req.ID, Repo: req.Repo, Ref: req.Ref, Branch: req.Branch, Base: req.Base, Head: req.Head, DeleteBranch: req.DeleteBranch, Actor: actorOf(c), Owner: ownerOf(c), Reserved: c.Scope == token.ScopeLandReserved}
	if req.ID != "" {
		if l, ok, err := s.d.Land.Repeat(r.Context(), asked); err != nil {
			s.landEnqueueError(w, err)
			return
		} else if ok {
			l, err := s.d.Land.Resignal(l)
			if err != nil {
				s.landEnqueueError(w, err)
				return
			}
			s.writeLand(w, r, http.StatusAccepted, l)
			return
		}
	}
	if s.d.Homes != nil {
		l, passed, err := s.d.Homes.Start(r.Context(), home.Land{ID: req.ID, Repo: req.Repo, Ref: req.Ref, Branch: req.Branch, Base: req.Base, Head: req.Head, DeleteBranch: req.DeleteBranch, Actor: asked.Actor}, c.Aud != "")
		if err != nil {
			s.landEnqueueError(w, err)
			return
		}
		if passed {
			writeJSON(w, http.StatusAccepted, l)
			return
		}
	}
	if !s.d.Land.RefAllowed(req.Ref) {
		writeError(w, codeRefNotAllowed, "no pattern of the land configuration names the ref")
		return
	}
	l, err := s.d.Land.Enqueue(r.Context(), asked)
	if err != nil {
		s.landEnqueueError(w, err)
		return
	}
	s.writeLand(w, r, http.StatusAccepted, l)
}

func (s *Server) getLand(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	repo := func() string {
		l, ok, err := s.d.Land.Get(r.Context(), id, 0, "")
		if err == nil && !ok {
			p, _ := s.passedLand(r, id)
			return p.Repo
		}
		return l.Repo
	}
	person, claims := s.lander, s.starterClaims
	if r.Method != http.MethodGet {
		person, claims = s.d.Human, s.landClaims
	}
	c, ok := claims(w, r, person, repo)
	if !ok {
		return
	}
	var wait time.Duration
	if v := r.URL.Query().Get("wait"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > int(land.MaxWait/time.Second) {
			writeError(w, codeInvalidBody, "wait must be 0 to 60 seconds")
			return
		}
		wait = time.Duration(n) * time.Second
	}
	known := land.State(r.URL.Query().Get("state"))
	switch known {
	case "", land.Queued, land.Checking, land.Landing, land.Landed, land.Failed:
	default:
		writeError(w, codeInvalidBody, "state is queued, checking, landing, landed or failed")
		return
	}
	if wait > 0 {
		release, free := s.limits.wait(ownerOf(c), c.Repo)
		if !free {
			w.Header().Set("Retry-After", "1")
			writeError(w, wardapi.CodeTooManyRequests, "too many reads of this key or person wait for a land at this time: wait and try again")
			return
		}
		defer release()
	}
	l, ok, err := s.d.Land.Get(r.Context(), id, 0, "")
	if c.Aud != "" && (l.Repo != c.Repo || !l.StartedBy(c.Actor.Device)) {
		ok = false
	}
	if err == nil && ok && l.Repo == c.Repo && wait > 0 {
		l, ok, err = s.d.Land.Get(r.Context(), id, wait, known)
	}
	if err == nil && !ok && c.Aud == "" {
		var p home.Land
		if p, err = s.passedLand(r, id); err == nil && p.ID != "" {
			s.readPassed(w, r, c, p, wait, known)
			return
		}
	}
	switch {
	case r.Context().Err() != nil:
	case err != nil:
		s.d.Logger.Error("read land", "error", err.Error())
		writeError(w, codeInternal, "internal error")
	case !ok:
		writeError(w, codeNotFound, "not found")
	case l.Repo != c.Repo:
		writeError(w, codeForbidden, "forbidden")
	default:
		s.writeLand(w, r, http.StatusOK, l)
	}
}

func (s *Server) cancelLand(w http.ResponseWriter, r *http.Request) {
	c, ok := s.operatorClaims(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	l, ok, err := s.d.Land.Cancel(r.Context(), id, actorOf(c))
	var p home.Land
	if err == nil && !ok {
		p, err = s.passedLand(r, id)
	}
	switch {
	case err != nil:
		s.d.Logger.Error("cancel land", "error", err.Error())
		writeError(w, codeInternal, "internal error")
	case p.ID != "":
		writeErrorDetails(w, wardapi.CodeHomeElsewhere, "the land runs at the home of its repository: cancel it there", map[string]any{"home": p.Home})
	case !ok:
		writeError(w, codeNotFound, "not found")
	case l.State.Ended():
		s.writeLand(w, r, http.StatusOK, l)
	default:
		s.writeLand(w, r, http.StatusAccepted, l)
	}
}

// passedLand returns the zero value when this ward passed no land with the id on.
func (s *Server) passedLand(r *http.Request, id string) (home.Land, error) {
	if s.d.Homes == nil {
		return home.Land{}, nil
	}
	l, _, err := s.d.Homes.Passed(r.Context(), id)
	return l, err
}

func (s *Server) readPassed(w http.ResponseWriter, r *http.Request, c token.Claims, p home.Land, wait time.Duration, known land.State) {
	if p.Repo != c.Repo {
		writeError(w, codeForbidden, "forbidden")
		return
	}
	l, err := s.d.Homes.Read(r.Context(), p, wait, known)
	if err != nil {
		s.landEnqueueError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, l)
}

// validLandID accepts an empty id and an id of 8 to 48 characters that begins with a letter or a digit. The id becomes a
// land id of motte with a suffix, and part of a ref name, so it holds only what both accept.
func validLandID(id string) bool {
	if id == "" {
		return true
	}
	if len(id) < 8 || len(id) > 48 {
		return false
	}
	for i, c := range id {
		alnum := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
		if !alnum && (i == 0 || c != '_' && c != '-') {
			return false
		}
	}
	return true
}

func (s *Server) landEnqueueError(w http.ResponseWriter, err error) {
	if e := (*home.Error)(nil); errors.As(err, &e) {
		writeErrorDetails(w, e.Body.Code, e.Body.Message, e.Body.Details)
		return
	}
	if errors.Is(err, context.Canceled) {
		return
	}
	if errors.Is(err, land.ErrRefused) {
		writeError(w, codeLandInvalid, "the branch cannot land on the ref: motte refuses its change, for example a range of more than 1000 commits")
		return
	}
	if errors.Is(err, land.ErrTooManyOpen) {
		writeError(w, codeTooManyLands, "the key or the person of this request has too many open lands, in this repository or in all: wait until some of them end")
		return
	}
	if errors.Is(err, land.ErrIDInUse) {
		writeError(w, codeLandIDInUse, "the id belongs to another land")
		return
	}
	s.d.Logger.Error("record land", "error", err.Error())
	writeError(w, codeInternal, "internal error")
}

func validCommit(s string) bool {
	if len(s) != 40 {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' && c < 'a' || c > 'f' {
			return false
		}
	}
	return true
}
