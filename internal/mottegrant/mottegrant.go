package mottegrant

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"go.majorcontext.com/motte/grant"
	"go.majorcontext.com/motte/signing"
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
	return s.mint(time.Now(), grant.Claims{Scope: scope, Repo: repo, Refs: refs, Subject: subject})
}

func (s Signer) mint(now time.Time, c grant.Claims) (string, time.Time, error) {
	exp := now.Add(grant.ShortLife)
	c.Exp = exp.Unix()
	tok, err := grant.Signer{Kid: s.Kid, Key: s.Key}.Mint(c)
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
	return c.source(grant.Claims{Scope: scope, Repo: repo, Refs: refs, Subject: subject})
}

// MergeSource names no person when by is nil.
func (c *Cache) MergeSource(repo, subject string, by *grant.OnBehalf, refs ...string) func(context.Context) (string, error) {
	return c.source(grant.Claims{Scope: grant.ScopeMerge, Repo: repo, Refs: refs, Subject: subject, OnBehalf: by})
}

// source keys the cache by every claim but the expiry, so a grant that names one person is never given for another.
func (c *Cache) source(claims grant.Claims) func(context.Context) (string, error) {
	return func(context.Context) (string, error) {
		raw, err := json.Marshal(claims)
		if err != nil {
			return "", err
		}
		key := string(raw)
		c.mu.Lock()
		defer c.mu.Unlock()
		now := time.Now()
		if c.Now != nil {
			now = c.Now()
		}
		if g, ok := c.grants[key]; ok && now.Sub(g.signed) <= Reuse {
			return g.tok, nil
		}
		tok, _, err := c.Signer.mint(now, claims)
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
