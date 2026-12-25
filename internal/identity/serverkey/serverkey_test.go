package serverkey_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.majorcontext.com/motte/meta"
	"go.majorcontext.com/motte/signing"

	"go.majorcontext.com/ward/internal/identity/devicekey"
	"go.majorcontext.com/ward/internal/identity/identitytest"
	"go.majorcontext.com/ward/internal/identity/serverkey"
	"go.majorcontext.com/ward/internal/state/memory"
	"go.majorcontext.com/ward/internal/token"
)

const audience = "https://ward.example.test"

func TestConformance(t *testing.T) {
	t.Parallel()
	identitytest.Run(t, func(t *testing.T) identitytest.Fixture {
		store, now := memory.New(), time.Unix(2_000_000, 0)
		var keys [2]*signing.Private
		for i := range keys {
			k, err := signing.Generate()
			if err != nil {
				t.Fatal(err)
			}
			keys[i] = k
		}
		kid := signing.KeyID(meta.ServerKidPrefix, keys[0].Public())
		if err := store.CreateKey(t.Context(), meta.Key{Kid: kid, Principal: "ward-a", Public: keys[0].Public().Raw(), Class: meta.KeyServer, Scopes: []string{"land"}, Repos: []string{identitytest.RepoA}, CreatedAt: now}, meta.Actor{}); err != nil {
			t.Fatal(err)
		}
		signed := func(k *signing.Private, exp time.Time) func(string) *http.Request {
			return func(repo string) *http.Request {
				tok, err := token.Signer{Kid: kid, Key: k}.Mint(token.Claims{Scope: token.ScopeLand, Repo: repo, Exp: exp.Unix(), Aud: audience, OnBehalf: &token.OnBehalf{Principal: "dev@example.test"}})
				if err != nil {
					t.Fatal(err)
				}
				r := httptest.NewRequest(http.MethodPost, "/v1/lands", nil)
				r.Header.Set("Authorization", "Bearer "+tok)
				return r
			}
		}
		valid := signed(keys[0], now.Add(devicekey.MaxLife))
		return identitytest.Fixture{Auth: serverkey.Authenticator{Keys: store, Audience: audience, Now: func() time.Time { return now }},
			Valid: valid, Expired: signed(keys[0], now), Forged: signed(keys[1], now.Add(time.Minute)),
			Revoked: func(repo string) *http.Request {
				if err := store.RevokeKey(t.Context(), kid, now, meta.Actor{}); err != nil {
					t.Fatal(err)
				}
				return valid(repo)
			}}
	})
}
