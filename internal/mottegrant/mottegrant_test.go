package mottegrant_test

import (
	"reflect"
	"testing"
	"time"

	"go.majorcontext.com/motte/grant"
	"go.majorcontext.com/motte/signing"
	"go.majorcontext.com/ward/internal/mottegrant"
)

func TestCacheReusesAGrantOnlyForItsFirstSeconds(t *testing.T) {
	t.Parallel()
	key, err := signing.Generate()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0)
	c := &mottegrant.Cache{Signer: mottegrant.Signer{Kid: "k", Key: key}, Now: func() time.Time { return now }}
	mint := func(refs ...string) string {
		scope := grant.ScopeRead
		if len(refs) > 0 {
			scope = grant.ScopeMerge
		}
		tok, err := c.Source(scope, "native:r", "ward", refs...)(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	first := mint()
	now = now.Add(mottegrant.Reuse)
	if mint() != first {
		t.Fatal("a second source of the same grant minted again within the reuse time")
	}
	if mint("main") == first {
		t.Fatal("a grant with other refs reused the first")
	}
	forPerson := func(by *grant.OnBehalf) string {
		tok, err := c.MergeSource("native:r", "ward", by, "main")(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		claims, err := grant.NewVerifier(grant.Key{Kid: "k", Public: key.Public(), Scopes: []grant.Scope{grant.ScopeMerge}}).Verify(tok, now)
		if err != nil || !reflect.DeepEqual(claims.OnBehalf, by) {
			t.Errorf("grant for %+v names %+v (%v): a grant of one person was given for another", by, claims.OnBehalf, err)
		}
		return tok
	}
	bot := &grant.OnBehalf{Principal: "a@b", Device: "dk_1", Agent: "ak_1", Label: "bot"}
	mine := forPerson(bot)
	for _, by := range []*grant.OnBehalf{nil, {Principal: "c@d"}, {Principal: "a@b"}, {Principal: "a@b", Device: "dk_1"}, {Principal: "a@b", Device: "dk_1", Agent: "ak_1"}, {Principal: "a@b", Device: "dk_1", Agent: "ak_2", Label: "bot"}} {
		forPerson(by)
	}
	if forPerson(bot) != mine {
		t.Error("a second grant for the same person was signed again within the reuse time")
	}
	now = now.Add(time.Second)
	if mint() == first {
		t.Fatal("a grant was reused after the reuse time, which leaves less than 45 s for a motte clock that runs ahead")
	}
}
