package server

import (
	"bytes"
	"context"
	"net/http"
	"slices"
	"strconv"

	"go.majorcontext.com/ward/internal/check"
	"go.majorcontext.com/ward/internal/checkoutput"
	"go.majorcontext.com/ward/internal/land"
	"go.majorcontext.com/ward/internal/plaintext"
	"go.majorcontext.com/ward/internal/token"
	"go.majorcontext.com/ward/runnerproto"
)

// keepsOutput reports whether a page may ever show the output of the check, so that ward asks a runner for no other output.
func (s *Server) keepsOutput(repo, name string) bool {
	return s.d.Outputs != nil && slices.Contains(s.d.Public[repo].Outputs, name)
}

// storeOutput keeps the output of a result that ward stored. The result stands without it.
func (s *Server) storeOutput(ctx context.Context, req check.Request, out *runnerproto.Output) {
	if out == nil || !s.keepsOutput(req.Repo, req.Check.Name) {
		return
	}
	// The clean text is never longer than the raw one, so it stays within the limit.
	text := plaintext.Clean(string(bytes.ToValidUTF8(out.Text, []byte("?"))))
	if err := s.d.Outputs.Put(ctx, req.ID, checkoutput.Output{Text: []byte(text), OmittedBytes: out.OmittedBytes, OmittedLines: out.OmittedLines}); err != nil {
		s.d.Logger.Warn("output not stored", "request_id", req.ID, "error", err.Error())
	}
}

// showsOutput reports whether pub lets everybody read the output of a run that l names. The check of a run reads the change
// from its base to its tree, so a run of another pair can hold text that no listed land has. A land that did not land has text
// that is not on the ref. UnlandedOutputs says that every change of the repository is public, so it removes both reasons.
func showsOutput(pub land.Public, l land.Land, run check.Run) bool {
	req := run.Request
	if req.Open || !slices.Contains(pub.Outputs, req.Check.Name) {
		return false
	}
	return pub.UnlandedOutputs && l.PassedBy(req.ID) || l.Judged(req.Tree, req.BaseTree) && (l.State == land.Landed || pub.UnlandedOutputs)
}

func (s *Server) getPublicOutput(w *heldAnswer, r *http.Request, pub land.Public) {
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
	for _, run := range runs {
		if run.Request.ID != r.PathValue("run") || s.d.Outputs == nil || !showsOutput(pub, l, run) {
			continue
		}
		out, found, err := s.d.Outputs.Get(r.Context(), run.Request.ID)
		if err != nil {
			s.publicFailure(w, r, err)
			return
		}
		if !found {
			break
		}
		w.age = endedAge
		h := w.Header()
		h.Set("Content-Type", "text/plain; charset=utf-8")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set(runnerproto.OmittedBytesHeader, strconv.FormatInt(out.OmittedBytes, 10))
		h.Set(runnerproto.OmittedLinesHeader, strconv.FormatInt(out.OmittedLines, 10))
		_, _ = w.Write(out.Text)
		return
	}
	writeError(w, codeNotFound, "not found")
}

// refuseScope answers a route that only a token with the scope lands:read may read.
func (s *Server) refuseScope(w http.ResponseWriter, r *http.Request) {
	if c, ok := s.authenticate(w, r); ok && c.Scope != token.ScopeLandsRead {
		writeError(w, codeForbidden, "forbidden")
	}
}
