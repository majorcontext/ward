// Command ward is the forge service on top of motte.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go.majorcontext.com/ward/internal/mirror"
	"go.majorcontext.com/ward/internal/serve"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const rootUsage = "usage: ward [version | runner [install FLAGS] | land [--ref REF] [--delete-branch=false] REPO BRANCH | land --cancel ID | token create|list|revoke | key add|list|repos|revoke | login [--print] | audit [FLAGS] | keygen --public FILE | check [--dir PATH] [--only NAME]]"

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
	if err := serve.Run(ctx, os.Getenv, nil, mirror.Options{Logger: logger}, nil, nil); err != nil {
		logger.Error("ward stopped", "error", err.Error())
		os.Exit(1)
	}
}
