package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"go.majorcontext.com/ward/internal/check"
	"go.majorcontext.com/ward/internal/checkoutput"
	"go.majorcontext.com/ward/internal/token"
)

// maxResultBody has room for the largest output in base64.
const maxResultBody = 64<<10 + (checkoutput.MaxBytes+2)/3*4

func (s *Server) postResult(w http.ResponseWriter, r *http.Request) {
	c, ok := s.authenticate(w, r)
	if !ok {
		return
	}
	if c.Scope != token.ScopeCheck {
		writeError(w, codeForbidden, "forbidden")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxResultBody))
	var p check.Posted
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err != nil || dec.Decode(&p) != nil || dec.More() || p.RequestID == "" {
		writeError(w, codeInvalidBody, "the body needs request_id, status, summary and log_url")
		return
	}
	if o := p.Output; o != nil && (len(o.Text) > checkoutput.MaxBytes || o.OmittedBytes < 0 || o.OmittedLines < 0) {
		writeError(w, codeInvalidBody, "the text of output has at most 1048576 bytes, and its omitted numbers are 0 or more")
		return
	}
	switch req, added, err := s.d.Checks.Post(r.Context(), c.Repo, c.Kid, p); {
	case err == nil:
		if added {
			s.storeOutput(r.Context(), req, p.Output)
		}
		w.WriteHeader(http.StatusOK)
	case errors.Is(err, check.ErrInvalid):
		writeError(w, codeInvalidBody, "status is pass or fail, summary has at most 4096 bytes and log_url at most 2048")
	case errors.Is(err, check.ErrUnknownRequest):
		writeError(w, codeNotFound, "not found")
	case errors.Is(err, check.ErrOtherRepo), errors.Is(err, check.ErrNotRegistered):
		writeError(w, codeForbidden, "forbidden")
	default:
		s.d.Logger.Error("record result", "error", err.Error())
		writeError(w, codeInternal, "internal error")
	}
}
