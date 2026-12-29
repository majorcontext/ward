package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"

	"go.majorcontext.com/ward/internal/runner"
)

// runRunner is `ward runner`. It leases and runs checks until ctx ends and returns the exit code.
func runRunner(ctx context.Context, getenv func(string) string, stderr io.Writer) int {
	log := slog.New(slog.NewJSONHandler(stderr, nil))
	cfg, err := runner.Load(getenv)
	if err != nil {
		fmt.Fprintln(stderr, "ward runner:", err)
		return 2
	}
	for _, dir := range []string{cfg.Options.WorkDir, cfg.Options.CacheDir} {
		if dir == "" {
			continue
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			fmt.Fprintln(stderr, "ward runner:", err)
			return 1
		}
	}
	cfg.Options.Log = log
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	r := runner.New(runCtx, cfg.Options)
	log.Info("ward runner started", "sandbox", cfg.SandboxKind)
	r.Pull(runCtx)
	r.Wait()
	return 0
}
