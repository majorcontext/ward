// Package fakeremote is a gitremote.Remote that keeps the refs of each URL in memory. It reads no object, so a test that uses it
// needs no git repository on the remote side.
package fakeremote

import (
	"context"
	"errors"
	"sync"

	"go.majorcontext.com/ward/internal/gitremote"
)

// Remote holds the refs of each URL.
type Remote struct {
	mu   sync.Mutex
	refs map[string]map[string]string
	fail map[string]gitremote.Kind
}

var _ gitremote.Remote = (*Remote)(nil)

// New returns a remote with no ref.
func New() *Remote {
	return &Remote{refs: map[string]map[string]string{}, fail: map[string]gitremote.Kind{}}
}

func (r *Remote) Fail(url string, k gitremote.Kind) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fail[url] = k
}

// Recover ends the failure of url.
func (r *Remote) Recover(url string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.fail, url)
}

func (r *Remote) failure(url string) error {
	if k, ok := r.fail[url]; ok {
		return &gitremote.Error{Kind: k, Transport: true, Err: errors.New("fakeremote: the call failed")}
	}
	return nil
}

func (r *Remote) List(_ context.Context, url string, _ gitremote.Cred) (map[string]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.failure(url); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for k, v := range r.refs[url] {
		out[k] = v
	}
	return out, nil
}

func (r *Remote) Push(_ context.Context, _, url string, _ gitremote.Cred, specs []gitremote.PushSpec) (map[string]gitremote.Outcome, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.failure(url); err != nil {
		return nil, err
	}
	if r.refs[url] == nil {
		r.refs[url] = map[string]string{}
	}
	refs, out := r.refs[url], map[string]gitremote.Outcome{}
	for _, s := range specs {
		if s.LeaseSet && refs[s.Ref] != s.Lease {
			out[s.Ref] = gitremote.Stale
			continue
		}
		if s.Commit == "" {
			delete(refs, s.Ref)
		} else {
			refs[s.Ref] = s.Commit
		}
		out[s.Ref] = gitremote.OK
	}
	return out, nil
}
