package server

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"

	"go.majorcontext.com/motte/api"
	"go.majorcontext.com/motte/meta"
	"go.majorcontext.com/motte/signing"

	"go.majorcontext.com/ward/internal/identity/devicekey"
	"go.majorcontext.com/ward/wardapi"
)

const (
	maxKeyBody = 16 << 10
	maxKid     = 128
)

func viewOfKey(k meta.Key) api.Key {
	return api.Key{Kid: k.Kid, Principal: k.Principal, PublicKey: base64.StdEncoding.EncodeToString(k.Public), Class: string(k.Class),
		Scopes: append([]string{}, k.Scopes...), Repos: append([]string{}, k.Repos...), CreatedAt: timeText(k.CreatedAt), RevokedAt: timeText(k.RevokedAt)}
}

func (s *Server) createKey(w http.ResponseWriter, r *http.Request) {
	c, ok := s.operatorClaims(w, r)
	if !ok {
		return
	}
	var req api.CreateKeyRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxKeyBody))
	dec.DisallowUnknownFields()
	err := dec.Decode(&req)
	if err == nil && dec.Decode(new(json.RawMessage)) != io.EOF {
		err = errors.New("the body holds more than one value")
	}
	raw, rawErr := base64.StdEncoding.DecodeString(req.PublicKey)
	pub, pubErr := signing.ParsePublicRaw(raw)
	class := meta.KeyClass(req.Class)
	tag, known := map[meta.KeyClass]string{meta.KeyEnclave: "dk_", meta.KeyFile: "dk_", meta.KeyServer: meta.ServerKidPrefix}[class]
	if err != nil || rawErr != nil || pubErr != nil || !validPrincipal(req.Principal) || !known ||
		!devicekey.Valid(req.Scopes, req.Repos) || !validKeyRepos(req.Repos) {
		writeError(w, codeInvalidBody, "the body needs principal, public_key, class enclave, file or server, scopes with land alone, and repos")
		return
	}
	k := meta.Key{Kid: signing.KeyID(tag, pub), Principal: req.Principal, Public: raw, Class: class, Scopes: req.Scopes, Repos: req.Repos, CreatedAt: s.d.Now()}
	switch err := s.d.Keys.CreateKey(r.Context(), k, actorOf(c)); {
	case err == nil:
		s.reloadKeys(r)
		writeJSON(w, http.StatusCreated, api.CreateKeyResponse{Kid: k.Kid, Key: viewOfKey(k)})
	case errors.Is(err, meta.ErrExists):
		writeError(w, codeKeyExists, "the key is already registered")
	default:
		s.d.Logger.Error("create key", "error", err.Error())
		writeError(w, codeInternal, "internal error")
	}
}

func validKeyRepos(repos []string) bool {
	return len(repos) > 0 && len(repos) <= maxTokenRepos && !slices.Contains(repos, "")
}

func (s *Server) setKeyRepos(w http.ResponseWriter, r *http.Request) {
	c, ok := s.operatorClaims(w, r)
	if !ok {
		return
	}
	var req api.KeyRepos
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxKeyBody))
	dec.DisallowUnknownFields()
	kid := r.PathValue("kid")
	if dec.Decode(&req) != nil || dec.Decode(new(json.RawMessage)) != io.EOF || !validKeyRepos(req.Repos) || len(kid) > maxKid {
		writeError(w, codeInvalidBody, "the body needs 1 to 64 repos")
		return
	}
	switch err := s.d.Keys.SetKeyRepos(r.Context(), kid, req.Repos, s.d.Now(), actorOf(c)); {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, meta.ErrNotFound):
		writeError(w, codeNotFound, "no active key of another server has this kid")
	default:
		s.d.Logger.Error("replace the repositories of a key", "error", err.Error())
		writeError(w, codeInternal, "internal error")
	}
}

func (s *Server) listKeys(w http.ResponseWriter, r *http.Request) {
	if !s.operator(w, r) {
		return
	}
	rows, err := s.d.Keys.Keys(r.Context())
	if err != nil {
		s.d.Logger.Error("list keys", "error", err.Error())
		writeError(w, codeInternal, "internal error")
		return
	}
	out := api.Keys{Keys: make([]api.Key, len(rows))}
	for i, row := range rows {
		out.Keys[i] = viewOfKey(row)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) revokeKey(w http.ResponseWriter, r *http.Request) {
	c, ok := s.operatorClaims(w, r)
	if !ok {
		return
	}
	kid := r.PathValue("kid")
	if len(kid) > maxKid {
		writeError(w, codeInvalidBody, "the kid is too long")
		return
	}
	switch err := s.d.Keys.RevokeKey(r.Context(), kid, s.d.Now(), actorOf(c)); {
	case err == nil:
		inForce := s.reloadKeys(r)
		s.d.Land.KeyRevoked()
		if !inForce {
			writeError(w, wardapi.CodeRevokeNotInForce, "the revoke is stored and not yet in force, because ward could not read the keys again: send the revoke again")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, meta.ErrNotFound):
		writeError(w, codeNotFound, "not found")
	default:
		s.d.Logger.Error("revoke key", "error", err.Error())
		writeError(w, codeInternal, "internal error")
	}
}

// A failed reload does not undo the stored change. The verifier can use its old copy until the next successful read.
func (s *Server) reloadKeys(r *http.Request) bool {
	err := s.d.KeyVerifier.Reload(r.Context())
	if err != nil {
		s.d.Logger.Error("reload keys", "error", err.Error())
	}
	return err == nil
}
