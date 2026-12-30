package token_test

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"go.majorcontext.com/motte/signing"
	"go.majorcontext.com/ward/internal/token"
)

func generate(t testing.TB) *signing.Private {
	t.Helper()
	k, err := signing.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// A lookup can wait for a registry read, and a token must not outlive its expiry by that wait.
func TestVerifyWithReadsTheClockAfterTheLookup(t *testing.T) {
	t.Parallel()
	key, now := generate(t), int64(1999)
	tok, err := token.Signer{Kid: "k", Key: key}.Mint(token.Claims{Scope: token.ScopeRead, Repo: "r", Exp: 2000})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := token.VerifyWith(tok, func() time.Time { return time.Unix(now, 0) }, func(string) (token.Key, bool) {
		now = 2000
		return token.Key{Public: key.Public(), Scopes: []token.Scope{token.ScopeRead}}, true
	}); err == nil {
		t.Error("accepted a token that expired during the lookup")
	}
}

func TestVerify(t *testing.T) {
	t.Parallel()
	key, otherKey, legacyKey := generate(t), generate(t), generate(t)
	pub := key.Public()
	now := time.Unix(1000, 0)
	scopes := []token.Scope{token.ScopeRead, token.ScopeLandsRead, token.ScopeLandReserved}
	v := token.NewVerifier(token.Key{Kid: "k", Public: pub, Scopes: scopes})
	withLegacy := v.AcceptWD1(token.Key{Kid: "old", Public: legacyKey.Public(), Scopes: scopes})
	mint := func(s token.Signer, c token.Claims) string {
		tok, err := s.Mint(c)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	signAs := func(k *signing.Private, prefix, ctx, claims string) string {
		p := base64.RawURLEncoding.EncodeToString([]byte(claims))
		sig, err := k.Sign(ctx, []byte(p))
		if err != nil {
			t.Fatal(err)
		}
		return prefix + p + "." + base64.RawURLEncoding.EncodeToString(sig)
	}
	good := token.Signer{Kid: "k", Key: key}
	valid := mint(good, token.Claims{Scope: token.ScopeRead, Repo: "native:r", Exp: 2000})
	legacy := signAs(legacyKey, "wd1.", "ward-token-v1", `{"kid":"old","scope":"read","repo":"r","exp":2000}`)
	parts := strings.SplitN(valid, ".", 3)
	tests := []struct {
		name string
		v    *token.Verifier
		tok  string
		ok   bool
	}{
		{"valid", v, valid, true},
		{"documented prefix and context", v, signAs(key, "wd2.", "ward-token-v2", `{"kid":"k","scope":"read","repo":"r","exp":2000}`), true},
		{"expired at exp", v, mint(good, token.Claims{Scope: token.ScopeRead, Repo: "r", Exp: 1000}), false},
		{"scope the key may not sign", v, mint(good, token.Claims{Scope: token.ScopeOperator, Exp: 2000}), false},
		{"other key", v, mint(token.Signer{Kid: "k", Key: otherKey}, token.Claims{Scope: token.ScopeRead, Repo: "r", Exp: 2000}), false},
		{"unknown kid", v, mint(token.Signer{Kid: "x", Key: key}, token.Claims{Scope: token.ScopeRead, Repo: "r", Exp: 2000}), false},
		{"wrong context", v, signAs(key, "wd2.", "ward-token-v1", `{"kid":"k","scope":"read","repo":"r","exp":2000}`), false},
		{"tampered payload", v, "wd2." + base64.RawURLEncoding.EncodeToString([]byte(`{"kid":"k","scope":"read","repo":"other","exp":2000}`)) + "." + parts[2], false},
		{"tampered signature", v, parts[0] + "." + parts[1] + "." + parts[2][:len(parts[2])-4] + "AAAA", false},
		{"no prefix", v, strings.TrimPrefix(valid, "wd2."), false},
		{"wrong prefix", v, "wd3." + parts[1] + "." + parts[2], false},
		{"wd1 refused when not accepted", v, legacy, false},
		{"wd1 accepted from a wd1 key", withLegacy, legacy, true},
		{"wd2 reader of lands", v, signAs(key, "wd2.", token.Context, `{"kid":"k","scope":"lands:read","repo":"r","exp":1800}`), true},
		{"reader of lands with no repository", v, signAs(key, "wd2.", token.Context, `{"kid":"k","scope":"lands:read","exp":1800}`), false},
		{"wd1 reader of lands", withLegacy, signAs(legacyKey, "wd1.", "ward-token-v1", `{"kid":"old","scope":"lands:read","repo":"r","exp":1800}`), false},
		{"wd2 land of reserved paths", v, signAs(key, "wd2.", token.Context, `{"kid":"k","scope":"land:reserved","repo":"r","exp":1800}`), true},
		{"wd1 land of reserved paths", withLegacy, signAs(legacyKey, "wd1.", "ward-token-v1", `{"kid":"old","scope":"land:reserved","repo":"r","exp":1800}`), false},
		{"expired wd1", withLegacy, signAs(legacyKey, "wd1.", "ward-token-v1", `{"kid":"old","scope":"read","repo":"r","exp":1000}`), false},
		{"wd1 scope the key may not sign", withLegacy, signAs(legacyKey, "wd1.", "ward-token-v1", `{"kid":"old","scope":"operator","exp":2000}`), false},
		{"wd1 key does not sign wd2", withLegacy, mint(token.Signer{Kid: "old", Key: legacyKey}, token.Claims{Scope: token.ScopeRead, Repo: "r", Exp: 2000}), false},
		{"wd2 key does not sign wd1", withLegacy, signAs(key, "wd1.", "ward-token-v1", `{"kid":"k","scope":"read","repo":"r","exp":2000}`), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := tt.v.Verify(tt.tok, now)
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
		return "wd2." + payload + "." + base64.RawURLEncoding.EncodeToString(sig)
	}
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"kid":"k","scope":"operator","exp":1500}`))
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

func TestVerifyLimitsTheLifeOfAnOperatorRunnerOrCheckToken(t *testing.T) {
	t.Parallel()
	key, now := generate(t), time.Unix(1000, 0)
	all := []token.Scope{token.ScopeRead, token.ScopeLand, token.ScopeOperator, token.ScopeRunner, token.ScopeCheck, token.ScopeLandsRead, token.ScopeLandReserved}
	mint := func(kid string, scope token.Scope, life time.Duration) string {
		tok, err := token.Signer{Kid: kid, Key: key}.Mint(token.Claims{Scope: scope, Repo: "r", Exp: now.Add(life).Unix()})
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	v := token.NewVerifier(token.Key{Kid: "k", Public: key.Public(), Scopes: all}, token.Key{Kid: "reader", Public: key.Public(), Scopes: all[:2]})
	for _, scope := range all {
		if _, err := v.Verify(mint("k", scope, 15*time.Minute), now); err != nil {
			t.Errorf("%s for 15 minutes: %v", scope, err)
		}
		_, err := v.Verify(mint("k", scope, 15*time.Minute+time.Second), now)
		if scope == token.ScopeRead || scope == token.ScopeLand {
			if err != nil {
				t.Errorf("%s for more than 15 minutes: %v", scope, err)
			}
			continue
		}
		if e := (*token.LifeError)(nil); !errors.As(err, &e) || !errors.Is(err, token.ErrToken) || e.Scope != scope || e.Kid != "k" {
			t.Errorf("%s for more than 15 minutes: %v, want a LifeError", scope, err)
		}
	}
	legacy := func(exp string) string {
		p := base64.RawURLEncoding.EncodeToString([]byte(`{"kid":"old","scope":"operator","exp":` + exp + `}`))
		sig, err := key.Sign("ward-token-v1", []byte(p))
		if err != nil {
			t.Fatal(err)
		}
		return "wd1." + p + "." + base64.RawURLEncoding.EncodeToString(sig)
	}
	old := v.AcceptWD1(token.Key{Kid: "old", Public: key.Public(), Scopes: all})
	for exp, ok := range map[string]bool{"1900": true, "1901": false, "9223372036854775807": false} {
		if _, err := old.Verify(legacy(exp), now); (err == nil) != ok {
			t.Errorf("a wd1 token with exp %s: %v", exp, err)
		}
	}
	if _, err := v.Verify(mint("reader", token.ScopeOperator, time.Hour), now); err != token.ErrToken {
		t.Errorf("a scope that the key may not sign: %v, want the plain ErrToken", err)
	}
}
