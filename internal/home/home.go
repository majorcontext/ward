// Package home passes a land on to the ward of the server that is the home of the repository.
package home

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.majorcontext.com/motte/api"
	"go.majorcontext.com/motte/client"
	"go.majorcontext.com/motte/grant"
	"go.majorcontext.com/motte/meta"
	"go.majorcontext.com/motte/signing"

	"go.majorcontext.com/ward/internal/land"
	"go.majorcontext.com/ward/internal/mottegrant"
	"go.majorcontext.com/ward/internal/token"
	"go.majorcontext.com/ward/wardapi"
)

const (
	// startLimit is below the 75 seconds that ward land waits for the answer of a POST, so the person sees the error of this
	// ward and not a cut connection.
	startLimit   = 60 * time.Second
	attemptLimit = 30 * time.Second
	readSlack    = 10 * time.Second
	tokenLife    = 60 * time.Second
	maxAnswer    = 1 << 20
	lookupBudget = 10 * time.Second
)

// Ward is the ward of another server: its public URL, and the key that is registered there for this ward.
type Ward struct {
	URL string
	Kid string
	Key *signing.Private
}

// Land is the record of a land that this ward passed on to Home.
type Land struct {
	ID, Repo, Ref, Branch, Base string
	Head                        string
	DeleteBranch                bool
	Home                        string
	Actor                       meta.Actor
}

// AuditEntry returns the audit row of the land at the time at. The home has the row of its end.
func (l Land) AuditEntry(at time.Time) meta.AuditEntry {
	e := meta.LandAudit(l.Repo, l.Ref, l.Actor)
	e.Result, e.At = "passed", at
	return e
}

func (l Land) repeats(first Land) bool {
	return l.Repo == first.Repo && l.Ref == first.Ref && l.Branch == first.Branch && (l.Base == "" || l.Base == first.Base) && (l.Head == "" || l.Head == first.Head) && l.DeleteBranch == first.DeleteBranch
}

// Store keeps the lands that this ward passed on.
type Store interface {
	// PassLand stores l with its audit row, or returns the passed land that has its ID already and stores nothing. It returns
	// land.ErrIDInUse when a land of this ward has the ID.
	PassLand(ctx context.Context, l Land) (Land, error)
	PassedLand(ctx context.Context, id string) (Land, bool, error)
}

// Error is an answer for the person: an error of this ward, or a refusal of the home as the home gave it.
type Error struct{ Body wardapi.Error }

func (e *Error) Error() string { return string(e.Body.Code) + ": " + e.Body.Message }

func failure(code wardapi.Code, home, format string, args ...any) error {
	e := &Error{wardapi.Error{Code: code, Message: fmt.Sprintf(format, args...)}}
	if home != "" {
		e.Body.Details = map[string]any{"home": home}
	}
	return e
}

type Config struct {
	// Wards holds the ward of each home by the name that motte gives the home.
	Wards    map[string]Ward
	MotteURL string
	Signer   mottegrant.Signer
	Store    Store
	Log      *slog.Logger
}

type Service struct {
	cfg    Config
	grants *mottegrant.Cache
	http   *http.Client
}

func New(cfg Config) *Service {
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	return &Service{cfg: cfg, grants: &mottegrant.Cache{Signer: cfg.Signer},
		http: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// Start passes l on when the home of its repository is another server, and reports false when this ward lands it. A land
// that another server passed on goes no further, so two servers that name each other as the home make no loop.
func (s *Service) Start(ctx context.Context, l Land, passed bool) (wardapi.Land, bool, error) {
	if l.ID != "" {
		first, ok, err := s.cfg.Store.PassedLand(ctx, l.ID)
		switch {
		case err != nil:
			return wardapi.Land{}, true, err
		case ok && (passed || !l.repeats(first)):
			return wardapi.Land{}, true, land.ErrIDInUse
		case ok:
			return s.start(ctx, first)
		}
	}
	name, err := s.homeOf(ctx, l.Repo)
	if err != nil || name == "" {
		return wardapi.Land{}, err != nil, err
	}
	if _, ok := s.cfg.Wards[name]; !ok || passed {
		return wardapi.Land{}, true, elsewhere(name)
	}
	if l.ID == "" {
		var b [16]byte
		if _, err := rand.Read(b[:]); err != nil {
			return wardapi.Land{}, true, err
		}
		l.ID = hex.EncodeToString(b[:])
	}
	l.Home = name
	first, err := s.cfg.Store.PassLand(ctx, l)
	if err != nil {
		return wardapi.Land{}, true, err
	}
	if !l.repeats(first) {
		return wardapi.Land{}, true, land.ErrIDInUse
	}
	return s.start(ctx, first)
}

func elsewhere(name string) error {
	return failure(wardapi.CodeHomeElsewhere, name, "the home of the repository is the server %q: land the change there", name)
}

// homeOf returns the name of the server that is the home of repo, and "" when it is the motte of this ward.
func (s *Service) homeOf(ctx context.Context, repo string) (string, error) {
	path, native := strings.CutPrefix(repo, "native:")
	if !native {
		return "", nil
	}
	row, err := mottegrant.ReadFirst(ctx, lookupBudget, repo, func(ctx context.Context, scope grant.Scope, repo string) (api.Repo, error) {
		return client.New(s.cfg.MotteURL, s.grants.Source(scope, repo, "ward"), client.WithBudget(lookupBudget)).Repo(ctx, path)
	})
	if err == nil && row.Repo != repo {
		err = errors.New("the answer names another repository or none")
	}
	switch {
	case errors.Is(err, client.ErrNotFound):
		return "", nil
	case err != nil:
		s.cfg.Log.Error("read the home of a repository", "repo", repo, "error", err.Error())
		if wire := (*client.Error)(nil); errors.As(err, &wire) && wire.Status >= 400 && wire.Status < 500 {
			why := fmt.Sprintf("motte answered %d %s", wire.Status, wire.Code)
			if errors.Is(err, mottegrant.ErrNeedsOperator) {
				why = "an operator must update motte, or give the key of ward the scope operator"
			}
			return "", &Error{wardapi.Error{Code: wardapi.CodeHomeUnknown, Details: map[string]any{"refused": true},
				Message: "motte refused to say which server is the home of the repository, so no land started: " + why}}
		}
		return "", failure(wardapi.CodeHomeUnknown, "", "motte did not say which server is the home of the repository, so no land started")
	}
	return row.Home, nil
}

// start asks the home for l. The home answers a repeat of an ID with the land that the first request made, so an answer
// that got lost is asked for once more.
func (s *Service) start(ctx context.Context, l Land) (wardapi.Land, bool, error) {
	body, err := json.Marshal(wardapi.LandRequest{ID: l.ID, Repo: l.Repo, Ref: l.Ref, Branch: l.Branch, Base: l.Base, Head: l.Head, DeleteBranch: l.DeleteBranch})
	if err != nil {
		return wardapi.Land{}, true, err
	}
	ctx, cancel := context.WithTimeout(ctx, startLimit)
	defer cancel()
	out, err := s.call(ctx, l, http.MethodPost, "/v1/lands", body, attemptLimit)
	if e := (*Error)(nil); errors.As(err, &e) && e.Body.Code == wardapi.CodeHomeUnavailable && ctx.Err() == nil {
		out, err = s.call(ctx, l, http.MethodPost, "/v1/lands", body, attemptLimit)
	}
	return out, true, err
}

// Passed returns the record of a land that this ward passed on.
func (s *Service) Passed(ctx context.Context, id string) (Land, bool, error) {
	return s.cfg.Store.PassedLand(ctx, id)
}

// Read reads l at its home, which holds the answer for wait as this ward does for a land of its own.
func (s *Service) Read(ctx context.Context, l Land, wait time.Duration, known wardapi.LandState) (wardapi.Land, error) {
	q := url.Values{}
	if wait > 0 {
		q.Set("wait", strconv.Itoa(int(wait/time.Second)))
	}
	if known != "" {
		q.Set("state", string(known))
	}
	return s.call(ctx, l, http.MethodGet, "/v1/lands/"+l.ID+"?"+q.Encode(), nil, wait+readSlack)
}

func (s *Service) call(ctx context.Context, l Land, method, path string, body []byte, limit time.Duration) (wardapi.Land, error) {
	w, ok := s.cfg.Wards[l.Home]
	if !ok {
		return wardapi.Land{}, elsewhere(l.Home)
	}
	tok, err := token.Signer{Kid: w.Kid, Key: w.Key}.Mint(token.Claims{Scope: token.ScopeLand, Repo: l.Repo, Aud: w.URL, Exp: time.Now().Add(tokenLife).Unix(),
		OnBehalf: &token.OnBehalf{Principal: l.Actor.Principal, Label: l.Actor.Label}})
	if err != nil {
		return wardapi.Land{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(w.URL, "/")+path, bytes.NewReader(body))
	if err != nil {
		return wardapi.Land{}, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	unavailable := func(why string) error {
		if errors.Is(ctx.Err(), context.Canceled) {
			return ctx.Err()
		}
		s.cfg.Log.Warn("the home of a repository did not answer", "home", l.Home, "land", l.ID, "method", method, "error", why)
		return failure(wardapi.CodeHomeUnavailable, l.Home, "the server %q, the home of the repository, gave no answer for the land %s: the land may go on there", l.Home, l.ID)
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return wardapi.Land{}, unavailable(err.Error())
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return wardapi.Land{}, unavailable(err.Error())
	}
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusAccepted {
		var out wardapi.Land
		if json.Unmarshal(raw, &out) != nil || out.ID != l.ID || out.Repo != l.Repo {
			return wardapi.Land{}, unavailable("the answer is not the land")
		}
		return out, nil
	}
	var refused wardapi.ErrorBody
	if resp.StatusCode < 400 || resp.StatusCode >= 500 || json.Unmarshal(raw, &refused) != nil {
		return wardapi.Land{}, unavailable(resp.Status)
	}
	switch refused.Error.Code {
	case wardapi.CodeNotFound, wardapi.CodeInvalidBody, wardapi.CodeLandInvalid, wardapi.CodeRefNotAllowed, wardapi.CodeLandIDInUse, wardapi.CodeTooManyLands, wardapi.CodeHomeElsewhere:
		return wardapi.Land{}, &Error{refused.Error}
	case wardapi.CodeUnauthorized, wardapi.CodeForbidden:
		s.cfg.Log.Error("the home of a repository refused the key of this ward", "home", l.Home, "kid", w.Kid, "repo", l.Repo)
		return wardapi.Land{}, failure(wardapi.CodeHomeRefused, l.Home, "the server %q, the home of the repository, does not let this server land there: an operator must register the key of this server for the repository", l.Home)
	}
	return wardapi.Land{}, unavailable(resp.Status + ": " + string(refused.Error.Code))
}
