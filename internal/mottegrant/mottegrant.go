package mottegrant

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/majorcontext/motte/grant"
	"github.com/majorcontext/motte/signing"
)

// Reuse is how long a Cache gives a grant again after it signs it. A grant lives grant.ShortLife on the clock of ward, and
// motte checks the expiry on its own clock with no grace, so a short reuse keeps most of the life for a motte clock that runs
// ahead.
const Reuse = 15 * time.Second

type Signer struct {
	Kid string
	Key *signing.Private
}

// The expiry is on the wall clock, because motte checks it on its own clock, so an injected clock must not move it.
func (s Signer) Mint(scope grant.Scope, repo, subject string, refs ...string) (string, time.Time, error) {
	return s.mint(time.Now(), scope, repo, subject, refs...)
}

func (s Signer) mint(now time.Time, scope grant.Scope, repo, subject string, refs ...string) (string, time.Time, error) {
	exp := now.Add(grant.ShortLife)
	tok, err := grant.Signer{Kid: s.Kid, Key: s.Key}.Mint(grant.Claims{Scope: scope, Repo: repo, Refs: refs, Subject: subject, Exp: exp.Unix()})
	return tok, exp, err
}

// Cache holds the grants that Signer mints and gives each one again for Reuse, because an ML-DSA signature for each request
// to motte is most of the CPU of a land.
type Cache struct {
	Signer Signer
	Now    func() time.Time
	mu     sync.Mutex
	grants map[string]cached
}

type cached struct {
	tok    string
	signed time.Time
}

func (c *Cache) Source(scope grant.Scope, repo, subject string, refs ...string) func(context.Context) (string, error) {
	key := strings.Join(append([]string{string(scope), repo, subject}, refs...), "\x00")
	return func(context.Context) (string, error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		now := time.Now()
		if c.Now != nil {
			now = c.Now()
		}
		if g, ok := c.grants[key]; ok && now.Sub(g.signed) <= Reuse {
			return g.tok, nil
		}
		tok, _, err := c.Signer.mint(now, scope, repo, subject, refs...)
		if err != nil {
			return "", err
		}
		if c.grants == nil {
			c.grants = map[string]cached{}
		}
		for k, g := range c.grants {
			if now.Sub(g.signed) > Reuse {
				delete(c.grants, k)
			}
		}
		c.grants[key] = cached{tok, now}
		return tok, nil
	}
}
