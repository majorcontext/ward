// Command ward is the forge service on top of motte.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	registry "go.majorcontext.com/motte/identity/devicekey"

	"go.majorcontext.com/ward/internal/check"
	"go.majorcontext.com/ward/internal/config"
	"go.majorcontext.com/ward/internal/dispatch/pull"
	"go.majorcontext.com/ward/internal/gitremote/gitbin"
	"go.majorcontext.com/ward/internal/home"
	"go.majorcontext.com/ward/internal/identity"
	"go.majorcontext.com/ward/internal/identity/oidc"
	"go.majorcontext.com/ward/internal/identity/serverkey"
	"go.majorcontext.com/ward/internal/identity/usertoken"
	"go.majorcontext.com/ward/internal/land"
	"go.majorcontext.com/ward/internal/mirror"
	"go.majorcontext.com/ward/internal/mottegrant"
	"go.majorcontext.com/ward/internal/prune"
	"go.majorcontext.com/ward/internal/server"
	statesqlite "go.majorcontext.com/ward/internal/state/sqlite"
	"go.majorcontext.com/ward/internal/syncer/gitsyncer"
	"go.majorcontext.com/ward/internal/telemetry"
	"go.majorcontext.com/ward/internal/token"
	"go.majorcontext.com/ward/internal/workflow/local"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const rootUsage = "usage: ward [version | runner [install FLAGS] | land [--ref REF] [--delete-branch=false] REPO BRANCH | token create|list|revoke | key add|list|repos|revoke | login [--print] | audit [FLAGS] | keygen --public FILE | check [--dir PATH] [--only NAME]]"

const shutdownGrace = 10 * time.Second

func main() {
	if mirror.MaybeAskpass(os.Args[1:], os.Stdout) {
		return
	}
	if wantsHelp(os.Args[1:]) {
		fmt.Println(rootUsage)
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "version" {
		fmt.Println("ward", version)
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "land" {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		code := runLand(ctx, os.Args[2:], os.Getenv, time.Now, os.Stdout, os.Stderr)
		stop()
		os.Exit(code)
	}
	if len(os.Args) > 1 && (os.Args[1] == "token" || os.Args[1] == "login" || os.Args[1] == "audit") {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		run := runToken
		switch os.Args[1] {
		case "login":
			run = runLogin
		case "audit":
			run = runAudit
		}
		code := run(ctx, os.Args[2:], os.Getenv, time.Now, os.Stdout, os.Stderr)
		stop()
		os.Exit(code)
	}
	if len(os.Args) > 1 && os.Args[1] == "key" {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		code := runKey(ctx, os.Args[2:], os.Getenv, time.Now, os.Stdin, os.Stdout, os.Stderr)
		stop()
		os.Exit(code)
	}
	if len(os.Args) > 1 && os.Args[1] == "keygen" {
		os.Exit(runKeygen(os.Args[2:], os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == "check" {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		code := runLocalCheck(ctx, os.Args[2:], time.Now, os.Stdout, os.Stderr)
		stop()
		os.Exit(code)
	}
	if len(os.Args) > 2 && os.Args[1] == "runner" && os.Args[2] == "install" {
		os.Exit(runRunnerInstall(os.Args[3:], os.Stdout, os.Stderr))
	}
	if len(os.Args) == 2 && os.Args[1] == "runner" {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		code := runRunner(ctx, os.Getenv, os.Stderr)
		stop()
		os.Exit(code)
	}
	if len(os.Args) > 1 {
		fmt.Fprintln(os.Stderr, rootUsage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(ctx, os.Getenv, nil, mirror.Options{Logger: logger}, nil, nil); err != nil {
		logger.Error("ward stopped", "error", err.Error())
		os.Exit(1)
	}
}

// run serves until ctx ends. A nil listener means that run listens on WARD_LISTEN. A non-nil adjust edits the loaded
// configuration: a test points a mirror at a plain HTTP remote with it. A non-nil observe sees each start and stop of a
// component.
func run(ctx context.Context, getenv func(string) string, ln net.Listener, opts mirror.Options, adjust func(*config.Config), observe hook) (err error) {
	if ln != nil {
		defer func() { _ = ln.Close() }()
	}
	cfg, err := config.Load(getenv)
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cfg.Mirror.Askpass = exe
	if adjust != nil {
		adjust(&cfg)
	}
	if err := os.MkdirAll(cfg.Mirror.DataDir, 0o755); err != nil {
		return err
	}
	var clock check.Clock
	if opts.Clock != nil {
		clock = opts.Clock
	}
	if opts.Drive == nil {
		opts.Drive = local.Factory
	}
	drive := opts.Drive
	var (
		store          *statesqlite.Store
		engine         *mirror.Engine
		pruner         *prune.Service
		checks         *check.Manager
		lands          *land.Service
		srv            *http.Server
		keys           *registry.Verifier
		keysDone       = make(chan struct{})
		shutdownTraces func(context.Context) error
		shutdownMetric func(context.Context) error
	)
	errc := make(chan error, 1)
	served := make(chan struct{})
	active := newInflight()
	life := &lifecycle{hook: observe}
	steps := []component{
		{name: "traces", start: func(ctx context.Context) (err error) {
			shutdownTraces, err = telemetry.Setup(ctx, cfg.OTLP)
			return err
		}, stop: func() { _ = shutdownTraces(context.Background()) }},
		{name: "store", start: func(ctx context.Context) (err error) {
			store, err = statesqlite.Open(ctx, cfg.StateFile)
			return err
		}, stop: func() { _ = store.Close() }},
		{name: "keys", start: func(ctx context.Context) error {
			keys = &registry.Verifier{Keys: store}
			go func() {
				defer close(keysDone)
				keys.Run(ctx)
			}()
			return nil
		}, stop: func() { <-keysDone }},
	}
	if len(cfg.Mirror.Mirrors) > 0 {
		steps = append(steps, component{name: "engine", start: func(ctx context.Context) error {
			opts = withGit(opts, cfg.Mirror, opts.Clock)
			engine = mirror.New(cfg.Mirror, store, opts)
			return engine.Start(ctx)
		}, stop: func() { engine.Wait() }})
	}
	steps = append(steps,
		component{name: "prune", start: func(ctx context.Context) error {
			pruner = prune.NewService(prune.Config{Store: store, Log: opts.Logger}, drive)
			return pruner.Start(ctx)
		}, stop: func() { pruner.Wait() }},
		component{name: "checks", start: func(ctx context.Context) error {
			checks = check.New(store, cfg.Runners, clock, opts.Logger, drive)
			return checks.Start(ctx)
		}, stop: func() { checks.Wait() }},
		component{name: "lands", start: func(ctx context.Context) error {
			lands = land.New(cfg.Land, store, checks, clock, opts.Logger, drive)
			return lands.Start(ctx)
		}, stop: func() { lands.Wait() }},
		component{name: "http", start: func(ctx context.Context) error {
			deps := server.Deps{Store: store, Verifier: token.NewVerifier(cfg.TrustedKeys...).AcceptWD1(cfg.TrustedKeysWD1...), Logger: opts.Logger, Land: lands, Checks: checks, UserTokens: store, Keys: store, KeyVerifier: keys, Servers: serverkey.Authenticator{Keys: store, Audience: cfg.Audience, Now: time.Now}, Audit: store, Now: time.Now}
			if len(cfg.Homes) > 0 {
				deps.Homes = home.New(home.Config{Wards: cfg.Homes, MotteURL: cfg.Land.URL, Signer: mottegrant.Signer{Kid: cfg.Land.Kid, Key: cfg.Land.Key}, Store: store, Log: opts.Logger})
			}
			var viaOIDC identity.Authenticator
			if cfg.OIDC != nil {
				var err error
				if viaOIDC, err = oidc.New(*cfg.OIDC); err != nil {
					return err
				}
			}
			deps.Human = identity.Chain(viaOIDC, usertoken.Authenticator{Store: store, Now: deps.Now})
			if len(cfg.Runners) > 0 {
				deps.Pull, deps.Grants = pull.New(store, cfg.Runners, clock), mottegrant.Signer{Kid: cfg.Land.Kid, Key: cfg.Land.Key}
			}
			if engine != nil {
				deps.Engine, deps.Registry = engine, engine.Registry()
			}
			var err error
			if ln == nil {
				if ln, err = net.Listen("tcp", cfg.Listen); err != nil {
					return err
				}
				defer func() {
					if err != nil {
						_ = ln.Close()
					}
				}()
			}
			handler := server.New(deps)
			if shutdownMetric, err = telemetry.SetupMetrics(ctx, cfg.OTLP, handler.Registry()); err != nil {
				return err
			}
			srv = newHTTPServer(ctx, active.wrap(handler))
			go func() {
				defer close(served)
				if cfg.TLSCert != "" {
					errc <- srv.ServeTLS(ln, cfg.TLSCert, cfg.TLSKey)
					return
				}
				errc <- srv.Serve(ln)
			}()
			return nil
		}, stop: func() {
			sctx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
			defer cancel()
			if srv.Shutdown(sctx) != nil {
				_ = srv.Close()
			}
			active.drain()
			_ = ln.Close()
			<-served
			_ = shutdownMetric(context.Background())
		}},
	)
	if err := life.start(ctx, steps...); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	defer life.stop()
	select {
	case err = <-errc:
	case <-ctx.Done():
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func withGit(opts mirror.Options, cfg mirror.Config, clock mirror.Clock) mirror.Options {
	var repos []string
	for _, en := range cfg.Mirrors {
		repos = append(repos, en.Repo)
	}
	runner := gitbin.Runner{Home: cfg.DataDir, Askpass: cfg.Askpass, Timeout: gitsyncer.DefaultTimeout}
	if opts.Remote == nil {
		opts.Remote = runner
	}
	if opts.Syncer == nil {
		opts.Syncer = gitsyncer.New(gitsyncer.Config{DataDir: cfg.DataDir, Askpass: cfg.Askpass, DiskBudget: cfg.DiskBudget, IdleTTL: cfg.IdleTTL, Repos: repos, Clock: clock, Log: opts.Logger})
	}
	return opts
}

func newHTTPServer(ctx context.Context, h http.Handler) *http.Server {
	return &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 128 << 10, BaseContext: func(net.Listener) context.Context { return ctx }}
}
