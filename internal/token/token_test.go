package token_test

import (
	"crypto/ed25519"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/majorcontext/motte/signing"
	"github.com/majorcontext/ward/internal/token"
)

func generate(t testing.TB) *signing.Private {
	t.Helper()
	k, err := signing.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestVerify(t *testing.T) {
	t.Parallel()
	key, otherKey := generate(t), generate(t)
	_, edKey, _ := ed25519.GenerateKey(nil)
	edTok := func(c string) string {
		p := base64.RawURLEncoding.EncodeToString([]byte(c))
		return "wd1." + p + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(edKey, []byte(p)))
	}
	pub := key.Public()
	now := time.Unix(1000, 0)
	v := token.NewVerifier(token.Key{Kid: "k", Public: pub, Scopes: []token.Scope{token.ScopeRead}})
	mint := func(s token.Signer, c token.Claims) string {
		tok, err := s.Mint(c)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	good := token.Signer{Kid: "k", Key: key}
	valid := mint(good, token.Claims{Scope: token.ScopeRead, Repo: "native:r", Exp: 2000})
	tests := []struct {
		name string
		tok  string
		ok   bool
	}{
		{"valid", valid, true},
		{"expired at exp", mint(good, token.Claims{Scope: token.ScopeRead, Repo: "r", Exp: 1000}), false},
		{"scope the key may not sign", mint(good, token.Claims{Scope: token.ScopeOperator, Exp: 2000}), false},
		{"other key", mint(token.Signer{Kid: "k", Key: otherKey}, token.Claims{Scope: token.ScopeRead, Repo: "r", Exp: 2000}), false},
		{"Ed25519 signature", edTok(`{"kid":"k","scope":"read","repo":"r","exp":2000}`), false},
		{"unknown kid", mint(token.Signer{Kid: "x", Key: key}, token.Claims{Scope: token.ScopeRead, Repo: "r", Exp: 2000}), false},
		{"tampered payload", "wd1.e30." + strings.SplitN(valid, ".", 3)[2], false},
		{"no prefix", strings.TrimPrefix(valid, "wd1."), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := v.Verify(tt.tok, now)
			if (err == nil) != tt.ok {
				t.Fatalf("Verify err = %v, want ok = %v", err, tt.ok)
			}
		})
	}
	for _, scope := range []token.Scope{token.ScopeRead, token.ScopeLand, token.ScopeCheck} {
		if _, err := good.Mint(token.Claims{Scope: scope, Exp: 2000}); err == nil {
			t.Fatalf("a %s token with no repo was minted", scope)
		}
	}
}

func TestAnMLDSATokenBindsItsContextAndSize(t *testing.T) {
	t.Parallel()
	key := generate(t)
	v := token.NewVerifier(token.Key{Kid: "k", Public: key.Public(), Scopes: []token.Scope{token.ScopeOperator}})
	sign := func(ctx, payload string) string {
		sig, err := key.Sign(ctx, []byte(payload))
		if err != nil {
			t.Fatal(err)
		}
		return "wd1." + payload + "." + base64.RawURLEncoding.EncodeToString(sig)
	}
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"kid":"k","scope":"operator","exp":2000}`))
	if _, err := v.Verify(sign(token.Context, payload), time.Unix(1000, 0)); err != nil {
		t.Errorf("a token in its context: %v", err)
	}
	if _, err := v.Verify(sign("motte-grant-v1", payload), time.Unix(1000, 0)); err == nil {
		t.Error("a signature of a motte grant was accepted as a token")
	}
	big := base64.RawURLEncoding.EncodeToString([]byte(`{"kid":"k","scope":"operator","exp":2000,"subject":"` + strings.Repeat("a", token.MaxTokenBytes) + `"}`))
	if _, err := v.Verify(sign(token.Context, big), time.Unix(1000, 0)); err == nil {
		t.Error("a signed token over the size limit was read")
	}
	if _, err := (token.Signer{Kid: "k", Key: key}).Mint(token.Claims{Scope: token.ScopeOperator, Subject: strings.Repeat("a", token.MaxTokenBytes), Exp: 2000}); err == nil {
		t.Error("an oversized token was minted")
	}
}
