// Package serverkey authenticates a request by a token that the registered key of another server signed for this ward.
package serverkey

import (
	"net/http"
	"slices"
	"strings"
	"time"

	registry "go.majorcontext.com/motte/identity/devicekey"
	"go.majorcontext.com/motte/meta"
	"go.majorcontext.com/motte/signing"

	"go.majorcontext.com/ward/internal/identity"
	"go.majorcontext.com/ward/internal/identity/devicekey"
	"go.majorcontext.com/ward/internal/token"
)

// Authenticator accepts a wd2 token of a key of the class server that names Audience, the public URL of this ward. An
// empty Audience accepts none. It reads the key from the store for each request, so a revoke and a new list of
// repositories hold at once.
type Authenticator struct {
	Keys     devicekey.Store
	Audience string
	Now      func() time.Time
}

var _ identity.Authenticator = Authenticator{}

// Authenticate gives the claims for the repository of the token when repo is empty. The subject is the person that the
// other server names, and the device of the actor is the kid of its key.
func (a Authenticator) Authenticate(r *http.Request, repo string) (token.Claims, error) {
	var key meta.Key
	c, err := token.VerifyServer(registry.RequestGrant(r), a.Audience, a.Now, func(kid string) (token.Key, bool) {
		if !strings.HasPrefix(kid, meta.ServerKidPrefix) {
			return token.Key{}, false
		}
		k, ok, err := a.Keys.ServerKey(r.Context(), kid)
		pub, pubErr := signing.ParsePublicRaw(k.Public)
		if !ok || err != nil || pubErr != nil {
			return token.Key{}, false
		}
		key = k
		return token.Key{Kid: kid, Public: pub, Scopes: []token.Scope{token.ScopeLand}}, true
	})
	if err != nil || repo != "" && c.Repo != repo || !slices.Contains(key.Repos, c.Repo) || c.Exp > a.Now().Add(devicekey.MaxLife).Unix() {
		return token.Claims{}, token.ErrToken
	}
	c.Subject, c.Actor = c.OnBehalf.Principal, token.Actor{Device: key.Kid, Class: string(meta.KeyServer), Label: c.OnBehalf.Label}
	return c, nil
}
