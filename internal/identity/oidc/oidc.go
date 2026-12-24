// Package oidc authenticates a request by a signed OIDC JWT from any issuer, and maps a claim of the JWT to the scope
// land on a repository with rules. An identity-aware proxy that signs a JWT with a key set is one configuration of it.
package oidc

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"go.majorcontext.com/ward/internal/identity"
	"go.majorcontext.com/ward/internal/token"
)

const (
	// refreshAfter bounds the use of a key that the issuer dropped. The cached keys stay in use until staleAfter only while
	// the fetch fails, so an outage of the issuer does not refuse a sign-in at once.
	refreshAfter = 5 * time.Minute
	staleAfter   = 75 * time.Minute
	// fetchWait limits the fetches that a token with an unknown kid, or an issuer that is down, can cause.
	fetchWait = time.Minute
	keysMax   = 64 << 10
)

// Config is the deployment of one issuer.
type Config struct {
	// Issuer is the exact value of the iss claim.
	Issuer string
	// Audience must be one of the aud claims.
	Audience string
	// KeysURL is the address of the key set. When it is empty, the key set is the jwks_uri of the discovery
	// document at <Issuer>/.well-known/openid-configuration.
	KeysURL string
	// Header names the header that carries the JWT. Default Authorization, as a Bearer token or the password of a
	// Basic credential. Any other header carries the JWT, bare or as a Bearer token.
	Header string
	// Claim names the claim that holds the subject text that the rules match. Default email.
	Claim string
	// RepoClaim names the claim that must equal the repository of the request. A rule with the principal identity.Any
	// needs it, because without it every subject of the issuer could land on every listed repository.
	RepoClaim string
	// Algs lists the accepted signature algorithms: RS256, RS384, RS512, ES256, ES384 or ML-DSA-65. Default RS256.
	Algs   []string
	Rules  []identity.Rule
	Client *http.Client
	Now    func() time.Time
}

// Authenticator verifies the JWT and applies the rules.
type Authenticator struct {
	cfg Config

	mu      sync.Mutex
	keys    map[string]crypto.PublicKey
	fetched time.Time
	good    time.Time
	// fetching is open while a fetch runs, so that one fetch runs at a time and none holds mu.
	fetching chan struct{}
}

const mlDSA65 = "ML-DSA-65"

var hashes = map[string]crypto.Hash{"RS256": crypto.SHA256, "RS384": crypto.SHA384, "RS512": crypto.SHA512, "ES256": crypto.SHA256, "ES384": crypto.SHA384}

// New checks cfg. A human identity may only land: it reads no status, posts no check result and mints no token.
func New(cfg Config) (*Authenticator, error) {
	if cfg.Issuer == "" || cfg.Audience == "" {
		return nil, errors.New("oidc: the issuer and the audience are required")
	}
	if err := identity.Validate(cfg.Rules); err != nil {
		return nil, fmt.Errorf("oidc: %w", err)
	}
	if cfg.RepoClaim == "" && slices.ContainsFunc(cfg.Rules, func(r identity.Rule) bool { return slices.Contains(r.Principals, identity.Any) }) {
		return nil, fmt.Errorf("oidc: the principal %q needs a repository claim, WARD_OIDC_REPO_CLAIM", identity.Any)
	}
	if len(cfg.Algs) == 0 {
		cfg.Algs = []string{"RS256"}
	}
	for _, a := range cfg.Algs {
		if _, ok := hashes[a]; !ok && a != mlDSA65 {
			return nil, fmt.Errorf("oidc: algorithm %q is not supported", a)
		}
	}
	if cfg.Header == "" {
		cfg.Header = "Authorization"
	}
	if cfg.Claim == "" {
		cfg.Claim = "email"
	}
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: 5 * time.Second}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Authenticator{cfg: cfg}, nil
}

type jwtClaims struct {
	Iss     string
	Aud     []string
	Exp     int64
	Nbf     int64
	Subject string
	Repo    string
}

func (a *Authenticator) token(r *http.Request) string {
	v := r.Header.Get(a.cfg.Header)
	if scheme, tok, ok := strings.Cut(v, " "); ok && strings.EqualFold(scheme, "Bearer") {
		return strings.TrimSpace(tok)
	}
	if !strings.EqualFold(a.cfg.Header, "Authorization") {
		return v
	}
	if _, pass, ok := r.BasicAuth(); ok {
		return pass
	}
	return ""
}

func (a *Authenticator) Authenticate(r *http.Request, repo string) (token.Claims, error) {
	jc, err := a.verify(a.token(r))
	if err != nil {
		return token.Claims{}, token.ErrToken
	}
	if a.cfg.RepoClaim != "" && (jc.Repo == "" || jc.Repo != repo) {
		return token.Claims{}, token.ErrToken
	}
	if !identity.Allows(a.cfg.Rules, jc.Subject, repo, a.cfg.Claim == "email") {
		return token.Claims{}, token.ErrToken
	}
	return identity.Claims(repo, jc.Subject, jc.Exp), nil
}

func (a *Authenticator) verify(token string) (jwtClaims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return jwtClaims{}, errors.New("not a JWT")
	}
	var head struct{ Alg, Kid string }
	var raw map[string]json.RawMessage
	if decode(parts[0], &head) != nil || decode(parts[1], &raw) != nil || !slices.Contains(a.cfg.Algs, head.Alg) {
		return jwtClaims{}, errors.New("bad JWT")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	key, err2 := a.key(head.Kid)
	if err != nil || err2 != nil {
		return jwtClaims{}, errors.New("bad signature or key")
	}
	if !verifySig(head.Alg, key, []byte(parts[0]+"."+parts[1]), sig) {
		return jwtClaims{}, errors.New("signature mismatch")
	}
	jc := jwtClaims{}
	_ = json.Unmarshal(raw["iss"], &jc.Iss)
	_ = json.Unmarshal(raw["exp"], &jc.Exp)
	_ = json.Unmarshal(raw["nbf"], &jc.Nbf)
	_ = json.Unmarshal(raw[a.cfg.Claim], &jc.Subject)
	_ = json.Unmarshal(raw[a.cfg.RepoClaim], &jc.Repo)
	verified := emailVerified(raw["email_verified"])
	var one string
	if json.Unmarshal(raw["aud"], &one) == nil {
		jc.Aud = []string{one}
	} else {
		_ = json.Unmarshal(raw["aud"], &jc.Aud)
	}
	now := a.cfg.Now().Unix()
	if jc.Iss != a.cfg.Issuer || !slices.Contains(jc.Aud, a.cfg.Audience) || jc.Exp == 0 || now >= jc.Exp || now < jc.Nbf || jc.Subject == "" || (a.cfg.Claim == "email" && !verified) {
		return jwtClaims{}, errors.New("claims refused")
	}
	return jc, nil
}

// emailVerified accepts an absent claim, true and "true". Every other value, null included, is not verified.
func emailVerified(v json.RawMessage) bool {
	if v == nil {
		return true
	}
	var b bool
	if json.Unmarshal(v, &b) == nil {
		return b
	}
	var s string
	return json.Unmarshal(v, &s) == nil && s == "true"
}

func verifySig(alg string, key crypto.PublicKey, signed, sig []byte) bool {
	if k, ok := key.(*mldsa.PublicKey); ok || alg == mlDSA65 {
		return ok && alg == mlDSA65 && mldsa.Verify(k, signed, sig, nil) == nil
	}
	h := hashes[alg]
	hash := h.New()
	hash.Write(signed)
	sum := hash.Sum(nil)
	switch k := key.(type) {
	case *rsa.PublicKey:
		return strings.HasPrefix(alg, "RS") && rsa.VerifyPKCS1v15(k, h, sum, sig) == nil
	case *ecdsa.PublicKey:
		size := (k.Curve.Params().BitSize + 7) / 8
		return strings.HasPrefix(alg, "ES") && len(sig) == 2*size &&
			ecdsa.Verify(k, sum, new(big.Int).SetBytes(sig[:size]), new(big.Int).SetBytes(sig[size:]))
	}
	return false
}

func decode(part string, v any) error {
	raw, err := base64.RawURLEncoding.DecodeString(part)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}

// key returns the public key of kid. A request needs a fetch of the key set when the cache is older than refreshAfter or kid
// is unknown. Fetches start at most once in fetchWait and run one at a time, outside the lock, and each request that needs one
// waits for the one that runs. It refuses a cache when staleAfter has passed since the last good fetch.
func (a *Authenticator) key(kid string) (crypto.PublicKey, error) {
	a.mu.Lock()
	now := a.cfg.Now()
	_, known := a.keys[kid]
	needs := !known || now.Sub(a.good) >= refreshAfter
	var wait chan struct{}
	if needs && (a.fetched.IsZero() || now.Sub(a.fetched) >= fetchWait) && a.fetching == nil {
		wait = make(chan struct{})
		a.fetching, a.fetched = wait, now
	}
	running := a.fetching
	a.mu.Unlock()
	switch {
	case wait != nil:
		a.refresh(wait, now)
	case needs && running != nil:
		<-running
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	k, known := a.keys[kid]
	if !known || a.cfg.Now().Sub(a.good) >= staleAfter {
		return nil, errors.New("unknown or stale key")
	}
	return k, nil
}

// refresh fetches the key set and then ends the fetch that wait stands for, also when the fetch panics.
func (a *Authenticator) refresh(wait chan struct{}, now time.Time) {
	var keys map[string]crypto.PublicKey
	defer func() {
		a.mu.Lock()
		if keys != nil {
			a.keys, a.good = keys, now
		}
		a.fetching = nil
		a.mu.Unlock()
		close(wait)
	}()
	keys, _ = a.fetch()
}

func (a *Authenticator) getJSON(url string, v any) error {
	resp, err := a.cfg.Client.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return json.NewDecoder(http.MaxBytesReader(nil, resp.Body, keysMax)).Decode(v)
}

func (a *Authenticator) fetch() (map[string]crypto.PublicKey, error) {
	url := a.cfg.KeysURL
	if url == "" {
		var doc struct {
			JWKSURI string `json:"jwks_uri"`
		}
		if err := a.getJSON(strings.TrimSuffix(a.cfg.Issuer, "/")+"/.well-known/openid-configuration", &doc); err != nil || doc.JWKSURI == "" {
			return nil, fmt.Errorf("discovery: %v", err)
		}
		url = doc.JWKSURI
	}
	var set struct {
		Keys []jwk `json:"keys"`
	}
	if err := a.getJSON(url, &set); err != nil {
		return nil, fmt.Errorf("key set: %w", err)
	}
	keys := map[string]crypto.PublicKey{}
	for _, k := range set.Keys {
		if k.Kid == "" {
			continue
		}
		if pub := parseKey(k); pub != nil {
			keys[k.Kid] = pub
		}
	}
	if len(keys) == 0 {
		return nil, errors.New("key set: no usable key")
	}
	return keys, nil
}

type jwk struct{ Kid, Kty, Alg, N, E, Crv, X, Y, Pub string }

func parseKey(k jwk) crypto.PublicKey {
	b := func(s string) *big.Int {
		raw, err := base64.RawURLEncoding.DecodeString(s)
		if err != nil {
			return nil
		}
		return new(big.Int).SetBytes(raw)
	}
	switch k.Kty {
	case "RSA":
		N, E := b(k.N), b(k.E)
		if N == nil || E == nil || !E.IsInt64() || E.Int64() > 1<<31-1 {
			return nil
		}
		return &rsa.PublicKey{N: N, E: int(E.Int64())}
	case "EC":
		curve := map[string]elliptic.Curve{"P-256": elliptic.P256(), "P-384": elliptic.P384()}[k.Crv]
		X, Y := b(k.X), b(k.Y)
		if curve == nil || X == nil || Y == nil || !curve.IsOnCurve(X, Y) {
			return nil
		}
		return &ecdsa.PublicKey{Curve: curve, X: X, Y: Y}
	case "AKP":
		raw, err := base64.RawURLEncoding.DecodeString(k.Pub)
		if err != nil || k.Alg != mlDSA65 {
			return nil
		}
		if pub, err := mldsa.NewPublicKey(mldsa.MLDSA65(), raw); err == nil {
			return pub
		}
	}
	return nil
}
