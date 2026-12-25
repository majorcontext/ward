// Package devicekey authenticates a request by a token that a registered device key signed, or that an agent key signed
// under a delegation of a registered device key. The registry rules are those of the package identity/devicekey of motte.
package devicekey

import (
	"context"
	"net/http"
	"slices"
	"time"

	"go.majorcontext.com/motte/grant"
	registry "go.majorcontext.com/motte/identity/devicekey"
	"go.majorcontext.com/motte/meta"

	"go.majorcontext.com/ward/internal/identity"
	"go.majorcontext.com/ward/internal/token"
)

// MaxLife is the longest remaining life of a token that Authenticator accepts, the skew of the clocks included. The
// holder signs a token for each request, so a longer one is a stored credential.
const MaxLife = grant.ShortLife + grant.Skew

// Store keeps the registry of device keys. It satisfies the registry that the Verifier of motte reads.
type Store interface {
	// CreateKey stores k and, in the same transaction, the audit row meta.KeyAudit of actor at k.CreatedAt. meta.ErrExists
	// when k.Kid exists, and then it stores neither.
	CreateKey(ctx context.Context, k meta.Key, actor meta.Actor) error
	// Keys lists every key, revoked ones included, oldest first, ties by kid.
	Keys(ctx context.Context) ([]meta.Key, error)
	// RevokeKey sets RevokedAt of kid to at once. A repeat keeps the first time and is not an error. An unknown kid of an
	// agent key inserts a revoked key of the class agent, so that an agent that the registry never saw can be refused.
	// Any other unknown kid is meta.ErrNotFound. A revoke that succeeds, a repeat included, stores the audit row meta.KeyAudit
	// of actor at the time at in the same transaction.
	RevokeKey(ctx context.Context, kid string, at time.Time, actor meta.Actor) error
	// SetKeyRepos replaces the repositories of the key kid of the class server and, in the same transaction, stores the
	// audit row meta.KeyAudit of actor at the time at. meta.ErrNotFound when no such key exists or it is revoked, and then
	// it stores neither.
	SetKeyRepos(ctx context.Context, kid string, repos []string, at time.Time, actor meta.Actor) error
	// ServerKey returns the key kid of the class server, and false when no such key exists or it is revoked.
	ServerKey(ctx context.Context, kid string) (meta.Key, bool, error)
}

// Valid reports whether a key may hold scopes on repos: the scope land alone, on at least one repository.
func Valid(scopes, repos []string) bool {
	return slices.Equal(scopes, []string{string(token.ScopeLand)}) && len(repos) > 0
}

// Authenticator accepts a wd2 token of a key that Keys resolves. The delegation of an agent key is in the header
// Motte-Delegation or after a space in the credential.
type Authenticator struct {
	Keys *registry.Verifier
	Now  func() time.Time
}

var _ identity.Authenticator = Authenticator{}

func (a Authenticator) Authenticate(r *http.Request, repo string) (token.Claims, error) {
	var held registry.Resolved
	c, err := token.VerifyWith(registry.RequestGrant(r), a.Now, func(kid string) (token.Key, bool) {
		var ok bool
		held, ok = a.Keys.Resolve(r.Context(), kid, registry.RequestDelegation(r))
		return token.Key{Kid: kid, Public: held.Public, Scopes: []token.Scope{token.ScopeLand}}, ok
	})
	if err != nil || c.Repo != repo || !slices.Contains(held.Scopes, string(c.Scope)) || !slices.Contains(held.Repos, repo) ||
		c.Exp > a.Now().Add(MaxLife).Unix() {
		return token.Claims{}, token.ErrToken
	}
	p := held.Principal
	c.Subject, c.Actor = p.Subject, token.Actor{Device: p.Device, Class: p.Class, Agent: p.Agent, Label: p.Label}
	return c, nil
}
