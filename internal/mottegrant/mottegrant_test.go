package mottegrant_test

import (
	"testing"
	"time"

	"github.com/majorcontext/motte/grant"
	"github.com/majorcontext/motte/signing"
	"github.com/majorcontext/ward/internal/mottegrant"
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
	now = now.Add(time.Second)
	if mint() == first {
		t.Fatal("a grant was reused after the reuse time, which leaves less than 45 s for a motte clock that runs ahead")
	}
}
