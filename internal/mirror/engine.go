// Package mirror keeps a one-way mirror from motte to external git remotes.
package mirror

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"go.majorcontext.com/ward/internal/gitcred"
	"go.majorcontext.com/ward/internal/gitremote"
	"go.majorcontext.com/ward/internal/mottegrant"
	"go.majorcontext.com/ward/internal/syncer"
	"go.majorcontext.com/ward/internal/workflow"

	"github.com/prometheus/client_golang/prometheus"

	"go.majorcontext.com/motte/client"
)

const (
	hookPath = "/v1/hooks/motte"
)

// EventSource says how ward learns of the ref events of motte.
type EventSource string

const (
	// EventsSubscription is the delivery of motte to the hook route of ward, with a catch-up. It needs the scope operator at motte.
	EventsSubscription EventSource = "subscription"
	// EventsPoll is a read of the events of each repository, with a read grant of that repository.
	EventsPoll EventSource = "poll"
)

// Config is the configuration of the engine.
type Config struct {
	DataDir    string
	Motte      MotteConfig
	PublicURL  string
	HookSecret []byte
	Mirrors    []Entry
	// Events is the event source. Empty means EventsSubscription.
	Events EventSource
	// GitHubAPI is the API base URL for the GitHub App credential. Empty means the default of the GitHub App credential.
	GitHubAPI  string
	DiskBudget int64
	IdleTTL    time.Duration
	// SeedMaxObjects and SeedMaxBytes bound one push of a seed. Zero means the default.
	SeedMaxObjects int
	SeedMaxBytes   int64
	// SeedMaxInflated bounds the sum of the object sizes of one push of a seed.
	SeedMaxInflated int64
	// Askpass is the program that git runs for the remote credential. It is the ward binary.
	Askpass string
}

// Options are the parts that a caller may replace.
type Options struct {
	Clock  Clock
	Logger *slog.Logger
	Remote gitremote.Remote
	Syncer syncer.Syncer
	Drive  workflow.Factory
	// Done is called after a unit of work ends: kind is batch, reconcile, catchup, read, reset, init, cleanup, seed or seed_refused, and mirror is empty
	// for work that belongs to no mirror. It must not block.
	Done func(kind, mirror string)
}

// Engine runs the mirror.
type Engine struct {
	cfg     Config
	store   Store
	motte   motteSigner
	syncer  syncer.Syncer
	remote  gitremote.Remote
	clock   Clock
	log     *slog.Logger
	done    func(kind, mirror string)
	m       *metrics
	entries map[string]Entry
	creds   map[string]gitcred.Credential
	driver  workflow.Handle
	reads   *reads
}

// New builds an engine over a state store.
func New(cfg Config, store Store, opts Options) *Engine {
	if opts.Clock == nil {
		opts.Clock = realClock{}
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.SeedMaxObjects == 0 {
		cfg.SeedMaxObjects = DefaultSeedMaxObjects
	}
	if cfg.SeedMaxInflated == 0 {
		cfg.SeedMaxInflated = DefaultSeedMaxInflated
	}
	if cfg.SeedMaxBytes == 0 {
		cfg.SeedMaxBytes = DefaultSeedMaxBytes
	}
	if opts.Remote == nil || opts.Syncer == nil || opts.Drive == nil {
		panic("mirror: Options.Remote, Options.Syncer and Options.Drive are required")
	}
	e := &Engine{
		remote: opts.Remote, syncer: opts.Syncer,
		cfg: cfg, store: store, clock: opts.Clock, log: opts.Logger, done: opts.Done,
		motte:   motteSigner{cfg: cfg.Motte, grants: &mottegrant.Cache{Signer: mottegrant.Signer{Kid: cfg.Motte.Kid, Key: cfg.Motte.Key}}, polls: cfg.Events == EventsPoll},
		reads:   &reads{start: opts.Clock.Now(), of: map[string]readState{}},
		entries: map[string]Entry{},
		creds:   map[string]gitcred.Credential{},
	}
	e.m = newMetrics(e)
	e.driver = opts.Drive(workflow.Bound{Step: e.step, Pending: e.pending, Clock: opts.Clock, Log: opts.Logger})
	for _, en := range cfg.Mirrors {
		e.entries[en.Name] = en
		e.creds[en.Name] = credentialOf(en, cfg.GitHubAPI, cfg.DataDir, opts.Clock)
	}
	return e
}

// Registry is the Prometheus registry of the engine.
func (e *Engine) Registry() *prometheus.Registry { return e.m.reg }

// Mirror returns the entry with the name.
func (e *Engine) Mirror(name string) (Entry, bool) {
	en, ok := e.entries[name]
	return en, ok
}

// Mirrors returns the entries in configuration order.
func (e *Engine) Mirrors() []Entry { return e.cfg.Mirrors }

// Polls reports whether ward reads the events itself, so that it serves no hook route.
func (e *Engine) Polls() bool { return e.cfg.Events == EventsPoll }

func (e *Engine) mirrorNames(repos ...string) []string {
	var out []string
	for _, en := range e.cfg.Mirrors {
		if len(repos) == 0 || slices.Contains(repos, en.Repo) {
			out = append(out, en.Name)
		}
	}
	return out
}

func (e *Engine) notify(kind, mirror string) {
	if e.done != nil {
		e.done(kind, mirror)
	}
}

func (e *Engine) hookURL() string { return e.cfg.PublicURL + hookPath }

// register creates the subscription and returns its id and cursor.
func (e *Engine) register(ctx context.Context) (id, cursor string, err error) {
	sub, err := e.motte.operator().CreateSubscription(ctx, subscriptionRequest(e.hookURL(), e.cfg.HookSecret))
	return sub.ID, sub.Cursor, err
}

// dropSubscriptions deletes every subscription that has the receiver URL of ward.
func (e *Engine) dropSubscriptions(ctx context.Context) error {
	c := e.motte.operator()
	subs, err := c.Subscriptions(ctx)
	if err != nil {
		return err
	}
	for _, s := range subs {
		if s.URL == e.hookURL() {
			if err := c.DeleteSubscription(ctx, s.ID); err != nil && !errors.Is(err, client.ErrNotFound) {
				return err
			}
		}
	}
	return nil
}

func (e *Engine) ensureSubscription(ctx context.Context) error {
	svc, err := e.store.Service(ctx)
	if err != nil {
		return err
	}
	subs, err := e.motte.operator().Subscriptions(ctx)
	if err != nil {
		return err
	}
	for _, s := range subs {
		if s.URL == e.hookURL() && s.ID == svc.SubscriptionID {
			return nil
		}
	}
	if err := e.dropSubscriptions(ctx); err != nil {
		return err
	}
	id, cursor, err := e.register(ctx)
	if err != nil {
		return err
	}
	if svc.EventsCursor != "" {
		cursor = svc.EventsCursor
	}
	return e.store.SetSubscription(ctx, id, cursor, false)
}

func (e *Engine) reset(ctx context.Context, version int64) error {
	if err := e.dropSubscriptions(ctx); err != nil {
		return err
	}
	id, cursor, err := e.register(ctx)
	if err != nil {
		return err
	}
	if err := e.store.FinishReset(ctx, id, cursor, version, e.mirrorNames(), e.clock.Now()); err != nil {
		return err
	}
	e.signalAll()
	e.log.Info("reset done")
	e.notify("reset", "")
	return nil
}

// Stats returns the summary of every mirror that has state.
func (e *Engine) Stats(ctx context.Context) ([]Stats, error) { return e.store.Stats(ctx) }

// Refs returns the refs of a mirror after the ref name, in name order.
func (e *Engine) Refs(ctx context.Context, name, after string, limit int) ([]Ref, error) {
	return e.store.Refs(ctx, name, after, limit)
}
