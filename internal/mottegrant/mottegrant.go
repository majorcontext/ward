package mottegrant

import (
	"time"

	"github.com/majorcontext/motte/grant"
	"github.com/majorcontext/motte/signing"
)

type Signer struct {
	Kid string
	Key *signing.Private
}

// The expiry is on the wall clock, because motte checks it on its own clock, so an injected clock must not move it.
func (s Signer) Mint(scope grant.Scope, repo, subject string, refs ...string) (string, time.Time, error) {
	exp := time.Now().Add(grant.ShortLife)
	tok, err := grant.Signer{Kid: s.Kid, Key: s.Key}.Mint(grant.Claims{Scope: scope, Repo: repo, Refs: refs, Subject: subject, Exp: exp.Unix()})
	return tok, exp, err
}
