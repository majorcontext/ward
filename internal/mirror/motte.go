package mirror

import (
	"context"
	"errors"
	"strings"
	"time"

	"go.majorcontext.com/motte/client"
	"go.majorcontext.com/motte/grant"
	"go.majorcontext.com/motte/signing"

	"go.majorcontext.com/ward/internal/mottegrant"
)

const callBudget = 30 * time.Second

// MotteConfig says how ward reaches motte and signs its grants.
type MotteConfig struct {
	URL string
	Kid string
	Key *signing.Private
}

type motteSigner struct {
	cfg    MotteConfig
	grants *mottegrant.Cache
	// polls refuses every operator grant.
	polls bool
}

func (m motteSigner) client(scope grant.Scope, repo string) *client.Client {
	return client.New(m.cfg.URL, m.source(scope, repo), client.WithBudget(callBudget))
}

func (m motteSigner) source(scope grant.Scope, repo string, refs ...string) func(context.Context) (string, error) {
	return m.grants.Source(scope, repo, "ward", refs...)
}

var errPolls = errors.New("ward uses no operator grant while it polls")

func (m motteSigner) operator() *client.Client {
	if m.polls {
		return client.New(m.cfg.URL, func(context.Context) (string, error) { return "", errPolls }, client.WithBudget(callBudget))
	}
	return m.client(grant.ScopeOperator, "")
}

func (m motteSigner) reader(repo string) *client.Client {
	return m.client(grant.ScopeRead, repo)
}

// gitURL is the smart HTTP URL of a repository text <prefix>:<path>.
func (m motteSigner) gitURL(repo string) string {
	prefix, path, _ := strings.Cut(repo, ":")
	return strings.TrimRight(m.cfg.URL, "/") + "/git/" + prefix + "/" + path + ".git"
}

func (m motteSigner) gitCreds(repo string) gitCreds {
	return m.bearer(grant.ScopeRead, repo)
}

func (m motteSigner) mergeCreds(repo string, refs ...string) gitCreds {
	return m.bearer(grant.ScopeMerge, repo, refs...)
}

func (m motteSigner) bearer(scope grant.Scope, repo string, refs ...string) gitCreds {
	return gitCreds{BearerURL: m.cfg.URL, Bearer: m.source(scope, repo, refs...)}
}
