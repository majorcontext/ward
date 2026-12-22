package server

import (
	"cmp"
	"errors"
	"net/http"
	"strconv"
	"time"

	"go.majorcontext.com/motte/api"
	"go.majorcontext.com/motte/meta"

	"go.majorcontext.com/ward/internal/token"
)

// actorOf names who made a request. A token of a trusted key need not name a subject, and its kid then stands for it.
func actorOf(c token.Claims) meta.Actor {
	a := c.Actor
	return meta.Actor{Principal: cmp.Or(c.Subject, c.Kid), Device: a.Device, Class: meta.KeyClass(a.Class), Agent: a.Agent, Label: a.Label}
}

func (s *Server) listAudit(w http.ResponseWriter, r *http.Request) {
	if !s.operator(w, r) {
		return
	}
	q := r.URL.Query()
	f := meta.AuditFilter{Principal: q.Get("principal"), Kid: q.Get("kid"), Repo: q.Get("repo")}
	limit := 0
	var sinceErr, limitErr error
	if v := q.Get("since"); v != "" {
		f.Since, sinceErr = time.Parse(time.RFC3339, v)
	}
	if v := q.Get("limit"); v != "" {
		if limit, limitErr = strconv.Atoi(v); limit < 1 {
			limitErr = strconv.ErrRange
		}
	}
	if sinceErr != nil || limitErr != nil {
		writeError(w, codeInvalidBody, "since is an RFC 3339 time and limit is a number from 1")
		return
	}
	rows, next, err := s.d.Audit.Audit(r.Context(), f, q.Get("cursor"), limit)
	switch {
	case errors.Is(err, meta.ErrBadCursor):
		writeError(w, codeInvalidBody, "the cursor does not parse")
		return
	case err != nil:
		s.d.Logger.Error("list audit", "error", err.Error())
		writeError(w, codeInternal, "internal error")
		return
	}
	out := api.AuditPage{Entries: make([]api.AuditEntry, len(rows)), Cursor: next}
	for i, e := range rows {
		a := e.Actor
		out.Entries[i] = api.AuditEntry{ID: e.ID, At: e.At.UTC().Format(time.RFC3339Nano), Route: e.Route, Repo: e.Repo, Ref: e.Ref, Result: e.Result,
			Principal: a.Principal, Device: a.Device, Agent: a.Agent, Label: a.Label, Class: string(a.Class), RequestID: e.RequestID}
	}
	writeJSON(w, http.StatusOK, out)
}
