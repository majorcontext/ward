// Package memory is the in-memory state store of ward. It implements the same store interfaces as the SQLite store and
// runs the same conformance suites. Its data lives as long as the value.
package memory

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"go.majorcontext.com/motte/meta"

	"go.majorcontext.com/ward/internal/audit"
	"go.majorcontext.com/ward/internal/check"
	"go.majorcontext.com/ward/internal/home"
	"go.majorcontext.com/ward/internal/identity/devicekey"
	"go.majorcontext.com/ward/internal/land"
	"go.majorcontext.com/ward/internal/mirror"
)

var (
	_ mirror.Store = (*Store)(nil)
	_ check.Store  = (*Store)(nil)
	_ land.Store   = (*Store)(nil)

	_ devicekey.Store = (*Store)(nil)
	_ audit.Store     = (*Store)(nil)
	_ home.Store      = (*Store)(nil)
)

type refKey struct{ mirror, ref string }

type lease struct {
	id, request, kid string
	until            time.Time
}

// Store keeps all state under one mutex, so each method is atomic as the interfaces require.
type Store struct {
	mu sync.Mutex

	service     mirror.Service
	mirrors     map[string]bool
	mirrorEpoch map[string]int64
	seeds       map[string]string
	seedRefs    map[refKey]mirror.SeedRef
	cleaned     map[string]bool
	refs        map[refKey]*mirror.Ref
	wants       map[[2]string]mirror.Want
	reads       map[string]string
	wantVersion map[string]int64

	requests []*check.Request
	results  []check.Result
	leases   []lease

	lands  []*land.Land
	keys   []meta.Key
	passed map[string]passed
	audit  []meta.AuditEntry

	now      func() time.Time
	closedAt map[string]time.Time
	endedAt  map[string]time.Time
	canceled map[string]bool
	seq      map[string]int64
	lastSeq  int64
}

type Option func(*Store)

// WithClock sets the clock that stamps the end of a land and the close of a check request. The default is the wall clock.
func WithClock(now func() time.Time) Option { return func(s *Store) { s.now = now } }

func (s *Store) stamp(key string) {
	s.lastSeq++
	s.seq[key] = s.lastSeq
}

// New returns an empty store.
func New(opts ...Option) *Store {
	s := &Store{
		service:     mirror.Service{LastSeq: map[int]int64{}, Events: mirror.EventsSubscription},
		mirrors:     map[string]bool{},
		mirrorEpoch: map[string]int64{},
		seeds:       map[string]string{},
		seedRefs:    map[refKey]mirror.SeedRef{},
		cleaned:     map[string]bool{},
		refs:        map[refKey]*mirror.Ref{},
		wants:       map[[2]string]mirror.Want{},
		reads:       map[string]string{},
		wantVersion: map[string]int64{},
		now:         time.Now,
		closedAt:    map[string]time.Time{},
		endedAt:     map[string]time.Time{},
		canceled:    map[string]bool{},
		seq:         map[string]int64{},
		passed:      map[string]passed{},
	}
	for _, o := range opts {
		o(s)
	}
	return s
}

func (s *Store) Close() error { return nil }

func (s *Store) Ping(context.Context) error { return nil }

func (s *Store) lock() func() {
	s.mu.Lock()
	return s.mu.Unlock
}

// clone copies a value through JSON, as the SQLite store stores it, so that the caller and the store never share a slice, a map
// or a pointer.
func clone[T any](v T) T {
	out, err := tryClone(v)
	if err != nil {
		panic(err)
	}
	return out
}

func tryClone[T any](v T) (T, error) {
	var out T
	raw, err := json.Marshal(v)
	if err != nil {
		return out, err
	}
	err = json.Unmarshal(raw, &out)
	return out, err
}
