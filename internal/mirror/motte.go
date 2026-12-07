package mirror

import (
	"context"
	"strings"
	"time"

	"github.com/majorcontext/motte/client"
	"github.com/majorcontext/motte/grant"
	"github.com/majorcontext/motte/signing"
)

const callBudget = 30 * time.Second

// MotteConfig says how ward reaches motte and signs its grants.
type MotteConfig struct {
	URL string
	Kid string
	Key *signing.Private
}

type motteSigner struct{ cfg MotteConfig }

// mint signs a grant that expires on the wall clock of motte, so it ignores the injected clock.
func (m motteSigner) mint(scope grant.Scope, repo string, refs ...string) (string, error) {
	return grant.Signer{Kid: m.cfg.Kid, Key: m.cfg.Key}.Mint(grant.Claims{Scope: scope, Repo: repo, Refs: refs, Subject: "ward", Exp: time.Now().Add(grant.ShortLife).Unix()})
}

func (m motteSigner) client(scope grant.Scope, repo string) *client.Client {
	return client.New(m.cfg.URL, func(context.Context) (string, error) { return m.mint(scope, repo) }, client.WithBudget(callBudget))
}

func (m motteSigner) operator() *client.Client {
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

// gitCreds returns the credential of a git run with a read grant. Each HTTP request of the run carries a new grant.
func (m motteSigner) gitCreds(repo string) gitCreds {
	return m.bearer(grant.ScopeRead, repo)
}

// mergeCreds returns the credential of one push to motte. Each HTTP request carries a new grant that moves only the stored refs that it names.
func (m motteSigner) mergeCreds(repo string, refs ...string) gitCreds {
	return m.bearer(grant.ScopeMerge, repo, refs...)
}

func (m motteSigner) bearer(scope grant.Scope, repo string, refs ...string) gitCreds {
	return gitCreds{BearerURL: m.cfg.URL, Bearer: func(context.Context) (string, error) { return m.mint(scope, repo, refs...) }}
}
