package mirror

import (
	"context"
	"strings"
	"time"

	"github.com/majorcontext/motte/client"
	"github.com/majorcontext/motte/grant"
	"github.com/majorcontext/motte/signing"

	"github.com/majorcontext/ward/internal/mottegrant"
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
}

func (m motteSigner) client(scope grant.Scope, repo string) *client.Client {
	return client.New(m.cfg.URL, m.source(scope, repo), client.WithBudget(callBudget))
}

func (m motteSigner) source(scope grant.Scope, repo string, refs ...string) func(context.Context) (string, error) {
	return m.grants.Source(scope, repo, "ward", refs...)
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

// gitCreds returns the credential of a git run with a read grant.
func (m motteSigner) gitCreds(repo string) gitCreds {
	return m.bearer(grant.ScopeRead, repo)
}

// mergeCreds returns the credential of one push to motte, with a grant that moves only the stored refs that it names.
func (m motteSigner) mergeCreds(repo string, refs ...string) gitCreds {
	return m.bearer(grant.ScopeMerge, repo, refs...)
}

func (m motteSigner) bearer(scope grant.Scope, repo string, refs ...string) gitCreds {
	return gitCreds{BearerURL: m.cfg.URL, Bearer: m.source(scope, repo, refs...)}
}
