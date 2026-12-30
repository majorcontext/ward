// Package token signs and verifies the caller tokens of ward.
package token

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"go.majorcontext.com/motte/grant"
	"go.majorcontext.com/motte/signing"
)

// ErrToken is the error of a rejected token. It never says why, except as a LifeError.
var ErrToken = errors.New("token: not accepted")

// MaxLife is how far ahead the exp of an operator, runner, check or lands:read token may be.
const MaxLife = 15 * time.Minute

// LifeError is the ErrToken of a token that is valid but for an exp more than MaxLife ahead. Only the holder of a trusted
// key can cause it, so it may tell the caller why.
type LifeError struct {
	Kid   string
	Scope Scope
}

func (e *LifeError) Error() string {
	return fmt.Sprintf("the exp of the %s token is more than %d minutes ahead", e.Scope, MaxLife/time.Minute)
}

func (e *LifeError) Unwrap() error { return ErrToken }

type Scope string

const (
	ScopeRead     Scope = "read"
	ScopeOperator Scope = "operator"
	ScopeLand     Scope = "land"
	ScopeCheck    Scope = "check"
	ScopeRunner   Scope = "runner"
	// ScopeLandsRead reads the public part of the lands of one repository.
	ScopeLandsRead Scope = "lands:read"
	// ScopeLandReserved is ScopeLand with the right to change a reserved path of a ref.
	ScopeLandReserved Scope = "land:reserved"
)

const (
	prefix       = "wd2."
	legacyPrefix = "wd1."
	// Context separates a token signature from every other signature of the same key.
	Context       = "ward-token-v2"
	legacyContext = "ward-token-v1"
	// MaxTokenBytes is the longest token that Mint makes and Verify reads.
	MaxTokenBytes = 32 << 10
)

// Claims name what a bearer may do. Subject is for logs and traces and grants nothing. Actor is never part of a token:
// the service sets it when a registered key signed the request, and it is zero for every other credential.
type Claims struct {
	Kid     string `json:"kid"`
	Scope   Scope  `json:"scope"`
	Repo    string `json:"repo,omitempty"`
	Subject string `json:"subject,omitempty"`
	Exp     int64  `json:"exp"`
	// Aud is the public URL of the ward that a token of another server is for. Only such a token has it, and it then has
	// the scope land and names the person in OnBehalf.
	Aud      string    `json:"aud,omitempty"`
	OnBehalf *OnBehalf `json:"on_behalf,omitempty"`
	Actor    Actor     `json:"-"`
}

// OnBehalf names the person that another server acts for. That server asserts it, and nobody here verifies it.
type OnBehalf struct {
	Principal string `json:"principal"`
	Label     string `json:"label,omitempty"`
}

// Actor names the registered key that signed a request for the principal in Subject: the kid of the device key, its
// class, and the kid of the agent key and the label that the device gave the agent, empty when the device itself signed.
type Actor struct {
	Device, Class, Agent, Label string
}

func (c Claims) valid() bool {
	if o := c.OnBehalf; c.Aud != "" || o != nil {
		return c.Aud != "" && o != nil && o.Principal != "" && c.Scope == ScopeLand && c.Repo != "" &&
			len(o.Label) <= grant.MaxLabelBytes && !strings.ContainsFunc(o.Label, unicode.IsControl)
	}
	switch c.Scope {
	case ScopeRead, ScopeLand, ScopeLandReserved, ScopeCheck, ScopeLandsRead:
		return c.Repo != ""
	case ScopeOperator, ScopeRunner:
		return true
	}
	return false
}

// Signer mints tokens with a private key.
type Signer struct {
	Kid string
	Key signing.Signer
}

// Mint signs c under the kid of the signer.
func (s Signer) Mint(c Claims) (string, error) {
	c.Kid = s.Kid
	if !c.valid() {
		return "", errors.New("token: claims are incomplete for the scope")
	}
	body, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(body)
	sig, err := s.Key.Sign(Context, []byte(payload))
	if err != nil {
		return "", err
	}
	tok := prefix + payload + "." + base64.RawURLEncoding.EncodeToString(sig)
	if len(tok) > MaxTokenBytes {
		return "", errors.New("token: the token is too long")
	}
	return tok, nil
}

// Key is a public key and the scopes that it may sign.
type Key struct {
	Kid    string
	Public signing.Public
	Scopes []Scope
}

// Verifier accepts tokens that one of its keys signed.
type Verifier struct {
	keys   map[string]Key
	legacy map[string]Key
}

func NewVerifier(keys ...Key) *Verifier {
	v := &Verifier{keys: make(map[string]Key, len(keys))}
	for _, k := range keys {
		v.keys[k.Kid] = k
	}
	return v
}

// AcceptWD1 returns a verifier that looks up the kid of a wd1 token in keys alone, and of a wd2 token in the keys of v
// alone. A second call replaces keys.
func (v *Verifier) AcceptWD1(keys ...Key) *Verifier {
	n := &Verifier{keys: v.keys, legacy: make(map[string]Key, len(keys))}
	for _, k := range keys {
		n.legacy[k.Kid] = k
	}
	return n
}

// Verify returns the claims of tok when a known key signed it, the key may sign the scope,
// the claims are complete, now is before Exp and the life of the scope is not too long.
func (v *Verifier) Verify(tok string, now time.Time) (Claims, error) {
	at := func() time.Time { return now }
	if strings.HasPrefix(tok, legacyPrefix) {
		c, err := verify(tok, legacyPrefix, legacyContext, "", at, func(kid string) (Key, bool) { k, ok := v.legacy[kid]; return k, ok })
		if c.Scope == ScopeLandsRead || c.Scope == ScopeLandReserved {
			return Claims{}, ErrToken
		}
		return c, err
	}
	return VerifyWith(tok, at, func(kid string) (Key, bool) { k, ok := v.keys[kid]; return k, ok })
}

// VerifyWith is Verify of a wd2 token for a key that the caller finds by the kid of the token. lookup may block, so the
// expiry is checked against the clock after it returns.
func VerifyWith(tok string, now func() time.Time, lookup func(kid string) (Key, bool)) (Claims, error) {
	return verify(tok, prefix, Context, "", now, lookup)
}

// VerifyServer is VerifyWith of a token that the key of another server signed for the ward at audience. Every other
// verification refuses such a token, so a token for one ward never works at another one.
func VerifyServer(tok, audience string, now func() time.Time, lookup func(kid string) (Key, bool)) (Claims, error) {
	if audience == "" {
		return Claims{}, ErrToken
	}
	return verify(tok, prefix, Context, audience, now, lookup)
}

func verify(tok, prefix, ctx, audience string, now func() time.Time, lookup func(kid string) (Key, bool)) (Claims, error) {
	if len(tok) > MaxTokenBytes {
		return Claims{}, ErrToken
	}
	rest, ok := strings.CutPrefix(tok, prefix)
	payload, sigText, found := strings.Cut(rest, ".")
	if !ok || !found {
		return Claims{}, ErrToken
	}
	body, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return Claims{}, ErrToken
	}
	var c Claims
	if json.Unmarshal(body, &c) != nil || c.Aud != audience {
		return Claims{}, ErrToken
	}
	key, ok := lookup(c.Kid)
	sig, err := base64.RawURLEncoding.DecodeString(sigText)
	if !ok || err != nil || !key.Public.Verify(ctx, []byte(payload), sig) {
		return Claims{}, ErrToken
	}
	at := now()
	if !slices.Contains(key.Scopes, c.Scope) || at.Unix() >= c.Exp || !c.valid() {
		return Claims{}, ErrToken
	}
	if c.Scope != ScopeRead && c.Scope != ScopeLand && c.Exp > at.Add(MaxLife).Unix() {
		return Claims{}, &LifeError{c.Kid, c.Scope}
	}
	return c, nil
}
