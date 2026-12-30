// Package server is the HTTP surface of ward.
package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"

	"go.majorcontext.com/motte/api"
	registry "go.majorcontext.com/motte/identity/devicekey"

	"go.majorcontext.com/ward/internal/audit"
	"go.majorcontext.com/ward/internal/check"
	"go.majorcontext.com/ward/internal/checkoutput"
	"go.majorcontext.com/ward/internal/dispatch/pull"
	"go.majorcontext.com/ward/internal/home"
	"go.majorcontext.com/ward/internal/identity"
	"go.majorcontext.com/ward/internal/identity/bearer"
	"go.majorcontext.com/ward/internal/identity/devicekey"
	"go.majorcontext.com/ward/internal/identity/usertoken"
	"go.majorcontext.com/ward/internal/land"
	"go.majorcontext.com/ward/internal/mirror"
	"go.majorcontext.com/ward/internal/mottegrant"
	"go.majorcontext.com/ward/internal/token"
	"go.majorcontext.com/ward/runnerproto"
)

const (
	maxHookBody = 64 << 10
	// bodyReadLimit bounds the read of every request body. The largest one is the output of a check.
	bodyReadLimit = 10 * time.Second
)

var tracer = otel.Tracer("go.majorcontext.com/ward/internal/server")

// Deps are what the handler needs. Engine is nil when no mirror is configured.
type Deps struct {
	Engine *mirror.Engine
	Land   *land.Service
	Checks *check.Manager
	// Pull is the queue of the pull repositories. It is nil when no repository has a pull runner.
	Pull *pull.Queue
	// Grants signs the motte read grants that a pull runner asks for on a lease.
	Grants   mottegrant.Signer
	Store    mirror.Store
	Verifier *token.Verifier
	// Human, when set, also authenticates the land routes and the lists. A caller token is tried first.
	Human identity.Authenticator
	// HumanHeader names a header other than Authorization that may carry the credential of Human. It may be empty.
	HumanHeader string
	// Keys, KeyVerifier and Audit are set together. Keys serves the administration of device keys to an operator token.
	// KeyVerifier reads Keys, and authenticates POST /v1/lands and GET /v1/lands/{id} before Human.
	Keys        devicekey.Store
	KeyVerifier *registry.Verifier
	Audit       audit.Store
	// Servers authenticates the key of another server on POST /v1/lands and GET /v1/lands/{id}. It is nil when Keys is.
	Servers identity.Authenticator
	// Homes, when set, passes on the lands of a repository whose home is another server.
	Homes *home.Service
	// Outputs keeps the output of the checks that Public names. Nil keeps none.
	Outputs checkoutput.Store
	// Public holds what the scope lands:read may see, by repository.
	Public map[string]land.Public
	// UserTokens, when set, serves the administration of per-user tokens to an operator token.
	UserTokens usertoken.Store
	Registry   *prometheus.Registry
	Logger     *slog.Logger
	Now        func() time.Time
}

// Server is the handler of every route.
type Server struct {
	d        Deps
	bearer   bearer.Authenticator
	lander   identity.Authenticator
	mux      *http.ServeMux
	requests *prometheus.CounterVec
	refused  *prometheus.CounterVec
	// readers holds a value for each request with the scope lands:read that runs.
	readers chan struct{}
	// writers holds a value for each large answer with that scope that ward writes.
	writers chan struct{}
	limits  limits
}

// New returns the handler.
func New(d Deps) *Server {
	if d.Logger == nil {
		d.Logger = slog.New(slog.DiscardHandler)
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Registry == nil {
		d.Registry = prometheus.NewRegistry()
	}
	s := &Server{d: d, mux: http.NewServeMux(), bearer: bearer.Authenticator{Verifier: d.Verifier, Now: d.Now}, lander: d.Human, readers: make(chan struct{}, publicReaders), writers: make(chan struct{}, publicWriters)}
	s.requests = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "ward_http_requests_total", Help: "Requests by route."}, []string{"route"})
	s.refused = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "ward_tokens_refused_total", Help: "Valid tokens that ward refused, by reason."}, []string{"reason"})
	s.refused.WithLabelValues(lifeReason)
	d.Registry.MustRegister(s.requests, s.refused)
	if d.Checks != nil {
		d.Registry.MustRegister(d.Checks.Collector())
	}
	s.mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	s.mux.HandleFunc("GET /ready", s.ready)
	s.mux.Handle("GET /metrics", promhttp.HandlerFor(d.Registry, promhttp.HandlerOpts{}))
	if d.Engine == nil || !d.Engine.Polls() {
		s.mux.HandleFunc("POST "+hookRoute, s.hook)
		s.mux.HandleFunc("POST "+hookRoute+"/reset", s.reset)
	}
	s.mux.HandleFunc("POST /v1/mirrors/reset", s.reset)
	s.mux.HandleFunc("GET /v1/mirrors", s.listMirrors)
	s.mux.HandleFunc("GET /v1/mirrors/{name}", s.getMirror)
	s.mux.HandleFunc("POST /v1/mirrors/{name}/reconcile", s.reconcile)
	s.mux.HandleFunc("POST /v1/lands", s.land)
	s.mux.HandleFunc("GET /v1/lands", s.publicOr(s.listLands, s.listPublicLands))
	s.mux.HandleFunc("GET /v1/lands/{id}", s.publicOr(s.getLand, s.getPublicLand))
	s.mux.HandleFunc("DELETE /v1/lands/{id}", s.cancelLand)
	s.mux.HandleFunc("GET /v1/lands/{id}/checks", s.publicOr(s.listLandChecks, s.listPublicChecks))
	s.mux.HandleFunc("GET /v1/lands/{id}/checks/{run}/output", s.publicOr(s.refuseScope, s.getPublicOutput))
	s.mux.HandleFunc("GET /v1/checks", s.listChecks)
	s.mux.HandleFunc("POST /v1/results", s.postResult)
	s.mux.HandleFunc("POST /v1/tokens", s.createUserToken)
	s.mux.HandleFunc("GET /v1/tokens", s.listUserTokens)
	s.mux.HandleFunc("DELETE /v1/tokens/{id}", s.revokeUserToken)
	if d.Keys != nil {
		s.lander = identity.Chain(devicekey.Authenticator{Keys: d.KeyVerifier, Now: d.Now}, d.Human)
		s.mux.HandleFunc("POST /v1/keys", s.createKey)
		s.mux.HandleFunc("GET /v1/keys", s.listKeys)
		s.mux.HandleFunc("PUT /v1/keys/{kid}/repos", s.setKeyRepos)
		s.mux.HandleFunc("DELETE /v1/keys/{kid}", s.revokeKey)
		s.mux.HandleFunc("GET /v1/audit", s.listAudit)
	}
	s.mux.HandleFunc("POST "+runnerproto.LeasesPath, s.lease)
	s.mux.HandleFunc("POST "+runnerproto.LeasesPath+"/{id}/renew", s.renew)
	s.mux.HandleFunc("POST "+runnerproto.LeasesPath+"/{id}/grant", s.motteGrant)
	return s
}

// Registry returns the metrics that /metrics serves.
func (s *Server) Registry() *prometheus.Registry { return s.d.Registry }

const hookRoute = "/v1/hooks/motte"

// statusRecorder notes whether a handler sent a status.
type statusRecorder struct {
	http.ResponseWriter
	wrote bool
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (r *statusRecorder) WriteHeader(status int) {
	r.wrote = true
	r.ResponseWriter.WriteHeader(status)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	r.wrote = true
	return r.ResponseWriter.Write(b)
}

// probe records the status that a mux error handler picks and drops its body.
type probe struct {
	header http.Header
	status int
}

func (p *probe) Header() http.Header         { return p.header }
func (p *probe) WriteHeader(status int)      { p.status = status }
func (p *probe) Write(b []byte) (int, error) { return len(b), nil }

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rec := &statusRecorder{ResponseWriter: w}
	route := "unmatched"
	ctx := (propagation.TraceContext{}).Extract(r.Context(), propagation.HeaderCarrier(r.Header))
	ctx, span := tracer.Start(ctx, "ward.serve")
	r = r.WithContext(ctx)
	defer func() {
		span.SetName("ward.serve " + route)
		span.SetAttributes(attribute.String("route", route))
		span.End()
	}()
	defer func() {
		if p := recover(); p != nil {
			s.d.Logger.Error("handler panic", "route", route, "panic", p, "stack", string(debug.Stack()))
			if !rec.wrote {
				writeError(rec, codeInternal, "internal error")
			}
		}
		s.requests.WithLabelValues(route).Inc()
	}()
	// The declared length does not say whether a request has a body.
	if r.Body != nil && r.Body != http.NoBody {
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(bodyReadLimit))
	}
	h, pattern := s.mux.Handler(r)
	if pattern != "" {
		route = pattern
		s.mux.ServeHTTP(rec, r)
		return
	}
	pr := &probe{header: w.Header()}
	h.ServeHTTP(pr, r)
	if pr.status == http.StatusMethodNotAllowed {
		writeError(rec, codeMethodNotAllowed, "method not allowed")
		return
	}
	writeError(rec, codeNotFound, "not found")
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if s.d.Store == nil || s.d.Store.Ping(ctx) != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) hook(w http.ResponseWriter, r *http.Request) {
	if s.d.Engine == nil {
		writeError(w, codeNotFound, "not found")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxHookBody))
	if err != nil {
		writeError(w, codeInvalidBody, "the body is too large or unreadable")
		return
	}
	switch err := s.d.Engine.Deliver(r.Context(), body, r.Header.Get(api.HeaderSignature)); {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, mirror.ErrSignature):
		writeError(w, codeUnauthorized, "unauthorized")
	case errors.Is(err, mirror.ErrBody):
		writeError(w, codeInvalidBody, "the body is not a ref event")
	default:
		s.d.Logger.Error("record delivery", "error", err.Error())
		writeError(w, codeInternal, "internal error")
	}
}

// authenticate returns the claims of the bearer token, or writes 401 and returns false.
func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) (token.Claims, bool) {
	c, err := s.bearer.Authenticate(r, "")
	if err != nil {
		s.unauthorized(w, err)
		return token.Claims{}, false
	}
	return c, true
}

const lifeReason = "life"

// unauthorized answers 401. A caller whose token only lives too long learns that, and so does the operator.
func (s *Server) unauthorized(w http.ResponseWriter, err error) {
	message := "unauthorized"
	if e := (*token.LifeError)(nil); errors.As(err, &e) {
		s.refused.WithLabelValues(lifeReason).Inc()
		s.d.Logger.Warn("token refused", "reason", lifeReason, "kid", e.Kid, "scope", string(e.Scope), "error", e.Error())
		message = "unauthorized: " + e.Error()
	}
	writeError(w, codeUnauthorized, message)
}

// operator returns true when the caller holds an operator token. Else it has written the answer.
func (s *Server) operator(w http.ResponseWriter, r *http.Request) bool {
	_, ok := s.operatorClaims(w, r)
	return ok
}

func (s *Server) operatorClaims(w http.ResponseWriter, r *http.Request) (token.Claims, bool) {
	c, ok := s.authenticate(w, r)
	if ok && c.Scope != token.ScopeOperator {
		writeError(w, codeForbidden, "forbidden")
		return c, false
	}
	return c, ok
}

func (s *Server) reset(w http.ResponseWriter, r *http.Request) {
	if !s.operator(w, r) {
		return
	}
	if s.d.Engine == nil {
		writeError(w, codeNotFound, "not found")
		return
	}
	if err := s.d.Engine.RequestReset(r.Context()); err != nil {
		writeError(w, codeInternal, "internal error")
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func (s *Server) reconcile(w http.ResponseWriter, r *http.Request) {
	if !s.operator(w, r) {
		return
	}
	if s.d.Engine == nil {
		writeError(w, codeNotFound, "not found")
		return
	}
	switch known, err := s.d.Engine.RequestReconcile(r.Context(), r.PathValue("name")); {
	case err != nil:
		writeError(w, codeInternal, "internal error")
		return
	case !known:
		writeError(w, codeNotFound, "not found")
		return
	}
	w.WriteHeader(http.StatusAccepted)
}
