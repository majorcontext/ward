package oidc_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.majorcontext.com/ward/internal/identity"
	"go.majorcontext.com/ward/internal/identity/identitytest"
	"go.majorcontext.com/ward/internal/identity/oidc"
	"go.majorcontext.com/ward/internal/token"
)

var _ identity.Authenticator = (*oidc.Authenticator)(nil)

const (
	issuer = "https://idp.example.test"
	aud    = "aud-tag"
)

var now = time.Unix(1_000_000, 0)

func claims(email string, exp time.Time) map[string]any {
	return map[string]any{"iss": issuer, "aud": []string{aud}, "email": email, "email_verified": true, "exp": exp.Unix(), "nbf": now.Add(-time.Minute).Unix()}
}

func newAuth(t *testing.T, iss *identitytest.Issuer) *oidc.Authenticator {
	t.Helper()
	a, err := oidc.New(oidc.Config{Issuer: issuer, Audience: aud, KeysURL: iss.URL, Now: func() time.Time { return now },
		Rules: []identity.Rule{{Principals: []string{"@Dev.test"}, Repos: []string{identitytest.RepoA}}}})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func request(jwt string) *http.Request {
	r, _ := http.NewRequest(http.MethodGet, "http://example.test/", nil)
	r.Header.Set("Authorization", "Bearer "+jwt)
	return r
}

func TestConformance(t *testing.T) {
	t.Parallel()
	identitytest.Run(t, func(t *testing.T) identitytest.Fixture {
		iss, rogue := identitytest.NewIssuer(t, "k1"), identitytest.NewIssuer(t, "k1")
		return identitytest.Fixture{Auth: newAuth(t, iss),
			Valid:   func(string) *http.Request { return request(iss.Sign(t, claims("dev@dev.test", now.Add(time.Hour)))) },
			Expired: func(string) *http.Request { return request(iss.Sign(t, claims("dev@dev.test", now.Add(-time.Second)))) },
			Forged:  func(string) *http.Request { return request(rogue.Sign(t, claims("dev@dev.test", now.Add(time.Hour)))) }}
	})
}

func TestRefusesClaimsOfAnotherApplicationOrPrincipal(t *testing.T) {
	t.Parallel()
	key := identitytest.NewIssuer(t, "k1")
	a := newAuth(t, key)
	for name, mutate := range map[string]func(map[string]any){
		"valid":           func(map[string]any) {},
		"audience":        func(c map[string]any) { c["aud"] = []string{"other"} },
		"issuer":          func(c map[string]any) { c["iss"] = "https://other.example.test" },
		"not yet":         func(c map[string]any) { c["nbf"] = now.Add(time.Minute).Unix() },
		"no email":        func(c map[string]any) { delete(c, "email") },
		"unverified":      func(c map[string]any) { c["email_verified"] = false },
		"no verification": func(c map[string]any) { delete(c, "email_verified") },
		"string true":     func(c map[string]any) { c["email_verified"] = "true" },
		"string false":    func(c map[string]any) { c["email_verified"] = "false" },
		"null":            func(c map[string]any) { c["email_verified"] = nil },
		"number":          func(c map[string]any) { c["email_verified"] = 1 },
		"not on the list": func(c map[string]any) { c["email"] = "dev@other.test" },
	} {
		c := claims("dev@dev.test", now.Add(time.Hour))
		mutate(c)
		_, err := a.Authenticate(request(key.Sign(t, c)), identitytest.RepoA)
		if (name == "valid" || name == "no verification" || name == "string true") != (err == nil) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

type failableKeys struct {
	down   bool
	during func()
}

func (f *failableKeys) RoundTrip(r *http.Request) (*http.Response, error) {
	if f.during != nil {
		f.during()
	}
	if f.down {
		return nil, errors.New("key set unreachable")
	}
	return http.DefaultTransport.RoundTrip(r)
}

func TestKeepsCachedKeysAfterAFailedRefreshUntilTheyAreStale(t *testing.T) {
	t.Parallel()
	iss := identitytest.NewIssuer(t, "k1")
	keys := &failableKeys{}
	at := now
	a, err := oidc.New(oidc.Config{Issuer: issuer, Audience: aud, KeysURL: iss.URL, Client: &http.Client{Transport: keys}, Now: func() time.Time { return at },
		Rules: []identity.Rule{{Principals: []string{"dev@dev.test"}, Repos: []string{identitytest.RepoA}}}})
	if err != nil {
		t.Fatal(err)
	}
	r := request(iss.Sign(t, claims("dev@dev.test", now.Add(3*time.Hour))))
	check := func(wantOK bool, after time.Duration) {
		t.Helper()
		at = now.Add(after)
		if _, err := a.Authenticate(r, identitytest.RepoA); (err == nil) != wantOK {
			t.Errorf("after %s with the key set down: err = %v, want ok = %v", after, err, wantOK)
		}
	}
	check(true, 0)
	keys.down = true
	check(true, 46*time.Minute)
	check(true, 73*time.Minute)
	keys.during = func() { at = at.Add(2 * time.Second) }
	check(false, 75*time.Minute-time.Second)
	check(false, 77*time.Minute)
}

type keySet struct {
	body    string
	fetches int
	hold    chan struct{}
}

func (k *keySet) RoundTrip(*http.Request) (*http.Response, error) {
	k.fetches++
	body := k.body
	if k.hold != nil {
		<-k.hold
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestADroppedKeyEndsWithOneFetchThatAllRequestsShare(t *testing.T) {
	t.Parallel()
	old := identitytest.NewIssuer(t, "k1")
	r := request(old.Sign(t, claims("dev@dev.test", now.Add(time.Hour))))
	old.Kid = "k3"
	unknown := request(old.Sign(t, claims("dev@dev.test", now.Add(time.Hour))))
	next := `{"keys":[{"kid":"k2","kty":"RSA","n":"AQAB","e":"AQAB"}]}`
	enc := base64.RawURLEncoding.EncodeToString
	set := fmt.Sprintf(`{"keys":[{"kid":"k1","kty":"RSA","n":%q,"e":"AQAB"}]}`, enc(old.Key.N.Bytes()))
	synctest.Test(t, func(t *testing.T) {
		keys, at := &keySet{body: set}, now
		a, err := oidc.New(oidc.Config{Issuer: issuer, Audience: aud, KeysURL: "http://keys.example.test", Client: &http.Client{Transport: keys}, Now: func() time.Time { return at },
			Rules: []identity.Rule{{Principals: []string{"dev@dev.test"}, Repos: []string{identitytest.RepoA}}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.Authenticate(r, identitytest.RepoA); err != nil {
			t.Fatal(err)
		}
		at, keys.body, keys.hold = now.Add(5*time.Minute), next, make(chan struct{})
		var accepted atomic.Int32
		for range 20 {
			go func() {
				if _, err := a.Authenticate(r, identitytest.RepoA); err == nil {
					accepted.Add(1)
				}
			}()
		}
		synctest.Wait()
		close(keys.hold)
		synctest.Wait()
		_, _ = a.Authenticate(unknown, identitytest.RepoA)
		if keys.fetches != 2 || accepted.Load() != 0 {
			t.Errorf("fetches = %d, accepted = %d, want 2 fetches and no use of the dropped key", keys.fetches, accepted.Load())
		}
	})
}

func TestDiscoveryCustomHeaderAndClaim(t *testing.T) {
	t.Parallel()
	iss := identitytest.NewIssuer(t, "k1")
	disc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"jwks_uri": iss.URL})
	}))
	t.Cleanup(disc.Close)
	a, err := oidc.New(oidc.Config{Issuer: disc.URL, Audience: aud, Header: "X-Identity-Jwt", Claim: "sub", Now: func() time.Time { return now },
		Rules: []identity.Rule{{Principals: []string{"user-1"}, Repos: []string{identitytest.RepoA}}}})
	if err != nil {
		t.Fatal(err)
	}
	r, _ := http.NewRequest(http.MethodGet, "http://example.test/", nil)
	r.Header.Set("X-Identity-Jwt", iss.Sign(t, map[string]any{"iss": disc.URL, "aud": aud, "sub": "user-1", "exp": now.Add(time.Hour).Unix()}))
	if c, err := a.Authenticate(r, identitytest.RepoA); err != nil || c.Subject != "user-1" {
		t.Errorf("claims = %+v, err = %v, want subject user-1", c, err)
	}
	r.Header.Set("X-Identity-Jwt", iss.Sign(t, map[string]any{"iss": disc.URL, "aud": aud, "sub": "User-1", "exp": now.Add(time.Hour).Unix()}))
	if _, err := a.Authenticate(r, identitytest.RepoA); err == nil {
		t.Error("an opaque claim matched with another case")
	}
}

func TestAcceptsES256AndRefusesAnUnlistedAlgorithm(t *testing.T) {
	t.Parallel()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	set := map[string]any{"keys": []map[string]string{{"kid": "e1", "kty": "EC", "crv": "P-256", "x": enc(key.X.Bytes()), "y": enc(key.Y.Bytes())}}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(set) }))
	t.Cleanup(srv.Close)
	head, _ := json.Marshal(map[string]string{"alg": "ES256", "kid": "e1"})
	body, _ := json.Marshal(claims("dev@dev.test", now.Add(time.Hour)))
	signed := enc(head) + "." + enc(body)
	sum := sha256.Sum256([]byte(signed))
	r, s, _ := ecdsa.Sign(rand.Reader, key, sum[:])
	jwt := signed + "." + enc(append(r.FillBytes(make([]byte, 32)), s.FillBytes(make([]byte, 32))...))
	for algs, wantOK := range map[string]bool{"ES256": true, "RS256": false} {
		a, err := oidc.New(oidc.Config{Issuer: issuer, Audience: aud, KeysURL: srv.URL, Algs: []string{algs}, Now: func() time.Time { return now },
			Rules: []identity.Rule{{Principals: []string{"@dev.test"}, Repos: []string{identitytest.RepoA}}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.Authenticate(request(jwt), identitytest.RepoA); (err == nil) != wantOK {
			t.Errorf("algorithms %s: err = %v, want ok = %v", algs, err, wantOK)
		}
	}
}

func TestMLDSA65(t *testing.T) {
	t.Parallel()
	key, _ := mldsa.GenerateKey(mldsa.MLDSA65())
	enc, p256 := base64.RawURLEncoding.EncodeToString, elliptic.P256().Params()
	set := fmt.Sprintf(`{"keys":[{"kid":"m1","kty":"AKP","alg":"ML-DSA-65","pub":%[1]q},{"kid":"m2","kty":"AKP","alg":"ML-DSA-87","pub":%[1]q},{"kid":"e1","kty":"EC","crv":"P-256","x":%[2]q,"y":%[3]q}]}`,
		enc(key.PublicKey().Bytes()), enc(p256.Gx.Bytes()), enc(p256.Gy.Bytes()))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(set)) }))
	t.Cleanup(srv.Close)
	a, err := oidc.New(oidc.Config{Issuer: issuer, Audience: aud, KeysURL: srv.URL, Header: "X-Identity-Jwt", Algs: []string{"ES256", "ML-DSA-65"}, Now: func() time.Time { return now },
		Rules: []identity.Rule{{Principals: []string{"@dev.test"}, Repos: []string{identitytest.RepoA}}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, alg, kid, prefix, context, subject string }{
		{"bare", "ML-DSA-65", "m1", "", "", "dev@dev.test"},
		{"bearer", "ML-DSA-65", "m1", "Bearer ", "", "dev@dev.test"},
		{"signed under a context", "ML-DSA-65", "m1", "", "other", ""},
		{"key of another parameter set", "ML-DSA-65", "m2", "", "", ""},
		{"EC key", "ML-DSA-65", "e1", "", "", ""},
		{"ES256 with an ML-DSA key", "ES256", "m1", "", "", ""},
	} {
		body, _ := json.Marshal(claims("dev@dev.test", now.Add(time.Hour)))
		signed := enc(fmt.Appendf(nil, `{"alg":%q,"kid":%q}`, c.alg, c.kid)) + "." + enc(body)
		sig, _ := key.Sign(nil, []byte(signed), &mldsa.Options{Context: c.context})
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("X-Identity-Jwt", c.prefix+signed+"."+enc(sig))
		if got, err := a.Authenticate(r, identitytest.RepoA); got.Subject != c.subject {
			t.Errorf("%s: subject = %q, err = %v, want %q", c.name, got.Subject, err, c.subject)
		}
	}
}

func TestAnySubjectLandsOnTheRepositoryOfItsClaimOnly(t *testing.T) {
	t.Parallel()
	iss, repoA, repoB := identitytest.NewIssuer(t, "k1"), identitytest.RepoA, identitytest.RepoB
	auth, err := oidc.New(oidc.Config{Issuer: issuer, Audience: aud, KeysURL: iss.URL, Claim: "workload", RepoClaim: "repo", Now: func() time.Time { return now },
		Rules: []identity.Rule{{Principals: []string{"*"}, Repos: []string{repoA}}}})
	if err != nil {
		t.Fatal(err)
	}
	a, b := strconv.Quote(repoA), strconv.Quote(repoB)
	for _, c := range []struct{ claim, value, land, subject string }{
		{"repo", a, repoA, "w1"}, {"repo", a, repoB, ""}, {"repo", b, repoA, ""}, {"repo", b, repoB, ""},
		{"repo", `""`, "", ""}, {"repo", "null", repoA, ""}, {"repo", "[" + a + "]", repoA, ""}, {"other", a, repoA, ""},
	} {
		jwt := iss.Sign(t, map[string]any{"iss": issuer, "aud": aud, "workload": "w1", c.claim: json.RawMessage(c.value), "exp": now.Unix() + 60})
		if got, err := auth.Authenticate(request(jwt), c.land); got.Subject != c.subject || err == nil && got.Scope != token.ScopeLand {
			t.Errorf("%s = %s on %q: claims = %+v, err = %v, want the subject %q", c.claim, c.value, c.land, got, err, c.subject)
		}
	}
}
