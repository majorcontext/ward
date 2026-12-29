// Package fake is the minimal implementation of sandbox.Sandbox for tests. It runs the argv on the host in its own
// process group. It isolates nothing, so no configuration may select it and cmd/ward never imports it.
package fake

import (
	"context"
	"errors"
	"os"
	"os/exec"

	"go.majorcontext.com/ward/internal/procgroup"
	"go.majorcontext.com/ward/internal/runner/sandbox"
	"go.majorcontext.com/ward/runnerproto"
)

// Sandbox runs the argv with no isolation. Level is the isolation that it reports, so a test can play a runner of any level.
// ImageCache is a host directory that stands for the cache of the image.
type Sandbox struct {
	Level      runnerproto.Isolation
	ImageCache string
}

var _ sandbox.Sandbox = Sandbox{}

func (s Sandbox) Isolation() runnerproto.Isolation { return s.Level }

func (s Sandbox) FillCache(_ context.Context, dir string) error {
	if s.ImageCache == "" {
		return errors.New("the image has no cache")
	}
	return os.CopyFS(dir, os.DirFS(s.ImageCache))
}

func (Sandbox) Run(ctx context.Context, spec sandbox.Spec) (sandbox.Outcome, error) {
	runCtx, cancel := context.WithTimeout(ctx, spec.Timeout)
	defer cancel()
	cmd := exec.Command(spec.Argv[0], spec.Argv[1:]...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = spec.Dir, spec.Output, spec.Output
	cmd.Env = append(os.Environ(), spec.Env...)
	if spec.Cache != "" {
		cmd.Env = append(cmd.Env, sandbox.CacheEnv(spec.Cache)...)
	}
	if spec.Diff != "" {
		cmd.Env = append(cmd.Env, "WARD_DIFF_FILE="+spec.Diff)
	}
	if spec.Egress != nil {
		cmd.Env = append(cmd.Env, sandbox.EgressEnv(*spec.Egress, spec.Egress.CAFile)...)
	}
	err := procgroup.Run(runCtx, cmd, nil)
	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return sandbox.Outcome{}, ctx.Err()
	case runCtx.Err() != nil:
		return sandbox.Outcome{TimedOut: true}, nil
	case errors.As(err, &exit):
		return sandbox.Outcome{ExitCode: exit.ExitCode()}, nil
	case errors.Is(err, exec.ErrNotFound):
		return sandbox.Outcome{ExitCode: 127}, nil
	}
	return sandbox.Outcome{}, err
}
