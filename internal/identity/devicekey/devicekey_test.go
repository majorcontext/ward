package devicekey_test

import (
	"encoding/base64"
	"net/http"
	"testing"
	"time"

	"go.majorcontext.com/motte/grant"
	registry "go.majorcontext.com/motte/identity/devicekey"
	"go.majorcontext.com/motte/meta"
	"go.majorcontext.com/motte/signing"

	"go.majorcontext.com/ward/internal/identity/devicekey"
	"go.majorcontext.com/ward/internal/identity/identitytest"
	"go.majorcontext.com/ward/internal/state/memory"
	"go.majorcontext.com/ward/internal/token"
)

var now = time.Unix(1_000_000, 0)

func clock() time.Time { return now }

func generate(t *testing.T, prefix string) (*signing.Private, string) {
	t.Helper()
	k, err := signing.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return k, signing.KeyID(prefix, k.Public())
}

func request(t *testing.T, k *signing.Private, kid, repo string, exp time.Time) *http.Request {
	t.Helper()
	tok, err := token.Signer{Kid: kid, Key: k}.Mint(token.Claims{Scope: token.ScopeLand, Repo: repo, Subject: "forged", Exp: exp.Unix()})
	if err != nil {
		t.Fatal(err)
	}
	r, _ := http.NewRequest(http.MethodGet, "http://example.test/", nil)
	r.Header.Set("Authorization", "Bearer "+tok)
	return r
}

func enroll(t *testing.T, s devicekey.Store, scope string) (*signing.Private, string) {
	t.Helper()
	k, kid := generate(t, "dk_")
	if err := s.CreateKey(t.Context(), meta.Key{Kid: kid, Principal: "dev@example.test", Public: k.Public().Raw(), Class: meta.KeyEnclave, Scopes: []string{scope}, Repos: []string{identitytest.RepoA}}, meta.Actor{}); err != nil {
		t.Fatal(err)
	}
	return k, kid
}

func TestConformance(t *testing.T) {
	t.Parallel()
	identitytest.Run(t, func(t *testing.T) identitytest.Fixture {
		store := memory.New()
		k, kid := enroll(t, store, "land")
		other, _ := generate(t, "dk_")
		signed := func(by *signing.Private, exp time.Time) func(string) *http.Request {
			return func(repo string) *http.Request { return request(t, by, kid, repo, exp) }
		}
		return identitytest.Fixture{Auth: devicekey.Authenticator{Keys: &registry.Verifier{Keys: store, Now: clock}, Now: clock},
			Valid: signed(k, now.Add(devicekey.MaxLife)), Expired: signed(k, now), Forged: signed(other, now.Add(time.Minute)),
			Revoked: func(repo string) *http.Request {
				if err := store.RevokeKey(t.Context(), kid, now, meta.Actor{}); err != nil {
					t.Fatal(err)
				}
				return request(t, k, kid, repo, now.Add(time.Minute))
			}}
	})
}

// The audit trail names the person, the device and the agent from these claims, so a subject that the holder writes into
// its token must never reach them.
func TestClaimsNameThePrincipalAndTheKeysThatSigned(t *testing.T) {
	t.Parallel()
	store := memory.New()
	device, dk := enroll(t, store, "land")
	agent, ak := generate(t, "ak_")
	delegation, err := grant.MintDelegation(device, grant.Delegation{Kid: dk, AgentKey: base64.StdEncoding.EncodeToString(agent.Public().Raw()), AgentKid: ak,
		Principal: "dev@example.test", Scopes: []string{"land"}, Repos: []string{identitytest.RepoA}, Label: "bot", Iat: now.Unix(), Exp: now.Add(time.Hour).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	a := devicekey.Authenticator{Keys: &registry.Verifier{Keys: store, Now: clock}, Now: clock}
	exp := now.Add(time.Minute)
	for _, c := range []struct {
		r    *http.Request
		want token.Claims
	}{
		{request(t, device, dk, identitytest.RepoA, exp), token.Claims{Kid: dk, Actor: token.Actor{Device: dk, Class: "enclave"}}},
		{request(t, agent, ak, identitytest.RepoA, exp), token.Claims{Kid: ak, Actor: token.Actor{Device: dk, Class: "enclave", Agent: ak, Label: "bot"}}},
	} {
		c.r.Header.Set(registry.DelegationHeader, delegation)
		c.want.Scope, c.want.Repo, c.want.Subject, c.want.Exp = token.ScopeLand, identitytest.RepoA, "dev@example.test", exp.Unix()
		if got, err := a.Authenticate(c.r, identitytest.RepoA); err != nil || got != c.want {
			t.Errorf("claims = %+v, %v, want %+v", got, err, c.want)
		}
	}
	reader, kid := enroll(t, store, "read")
	fresh := devicekey.Authenticator{Keys: &registry.Verifier{Keys: store, Now: clock}, Now: clock}
	if got, err := fresh.Authenticate(request(t, reader, kid, identitytest.RepoA, exp), identitytest.RepoA); err == nil {
		t.Errorf("a key with no scope land gives %+v", got)
	}
}
