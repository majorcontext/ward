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

	"github.com/majorcontext/motte/api"

	"github.com/majorcontext/ward/internal/check"
	"github.com/majorcontext/ward/internal/dispatch/pull"
	"github.com/majorcontext/ward/internal/identity"
	"github.com/majorcontext/ward/internal/identity/bearer"
	"github.com/majorcontext/ward/internal/identity/usertoken"
	"github.com/majorcontext/ward/internal/land"
	"github.com/majorcontext/ward/internal/mirror"
	"github.com/majorcontext/ward/internal/mottegrant"
	"github.com/majorcontext/ward/internal/token"
	"github.com/majorcontext/ward/runnerproto"
)

const maxHookBody = 64 << 10

var tracer = otel.Tracer("github.com/majorcontext/ward/internal/server")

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
	// Human, when set, also authenticates the land routes. A caller token is tried first.
	Human identity.Authenticator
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
	mux      *http.ServeMux
	requests *prometheus.CounterVec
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
	s := &Server{d: d, mux: http.NewServeMux(), bearer: bearer.Authenticator{Verifier: d.Verifier, Now: d.Now}}
	s.requests = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "ward_http_requests_total", Help: "Requests by route."}, []string{"route"})
	d.Registry.MustRegister(s.requests)
	s.mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	s.mux.HandleFunc("GET /ready", s.ready)
	s.mux.Handle("GET /metrics", promhttp.HandlerFor(d.Registry, promhttp.HandlerOpts{}))
	s.mux.HandleFunc("POST "+hookRoute, s.hook)
	s.mux.HandleFunc("POST "+hookRoute+"/reset", s.reset)
	s.mux.HandleFunc("GET /v1/mirrors", s.listMirrors)
	s.mux.HandleFunc("GET /v1/mirrors/{name}", s.getMirror)
	s.mux.HandleFunc("POST /v1/mirrors/{name}/reconcile", s.reconcile)
	s.mux.HandleFunc("POST /v1/lands", s.land)
	s.mux.HandleFunc("GET /v1/lands", s.listLands)
	s.mux.HandleFunc("GET /v1/lands/{id}", s.getLand)
	s.mux.HandleFunc("GET /v1/lands/{id}/checks", s.listLandChecks)
	s.mux.HandleFunc("GET /v1/checks", s.listChecks)
	s.mux.HandleFunc("POST /v1/results", s.postResult)
	s.mux.HandleFunc("POST /v1/tokens", s.createUserToken)
	s.mux.HandleFunc("GET /v1/tokens", s.listUserTokens)
	s.mux.HandleFunc("DELETE /v1/tokens/{id}", s.revokeUserToken)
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
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(bodyReadLimit))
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
	if c, err := s.bearer.Authenticate(r, ""); err == nil {
		return c, true
	}
	writeError(w, codeUnauthorized, "unauthorized")
	return token.Claims{}, false
}

// operator returns true when the caller holds an operator token. Else it has written the answer.
func (s *Server) operator(w http.ResponseWriter, r *http.Request) bool {
	c, ok := s.authenticate(w, r)
	if ok && c.Scope != token.ScopeOperator {
		writeError(w, codeForbidden, "forbidden")
		return false
	}
	return ok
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
