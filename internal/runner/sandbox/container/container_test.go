package container_test

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.majorcontext.com/ward/internal/runner/sandbox"
	"go.majorcontext.com/ward/internal/runner/sandbox/container"
	"go.majorcontext.com/ward/internal/runner/sandbox/sandboxtest"
	"go.majorcontext.com/ward/runnerproto"
)

func engine(t *testing.T) string {
	t.Helper()
	for _, e := range []string{os.Getenv("WARD_TEST_ENGINE"), "docker", "podman"} {
		if e == "" {
			continue
		}
		if _, err := exec.LookPath(e); err == nil && exec.Command(e, "info").Run() == nil {
			return e
		}
	}
	if os.Getenv("WARD_REQUIRE_ENGINE") != "" {
		t.Fatal("WARD_REQUIRE_ENGINE is set and no container engine answers")
	}
	t.Skip("no container engine")
	return ""
}

// stubEngine is an engine that pulls an image, and whose run ends with a code and leaves a container with a start time.
func stubEngine(t *testing.T, code int, startedAt string) sandbox.Sandbox {
	t.Helper()
	e := filepath.Join(t.TempDir(), "engine")
	script := fmt.Sprintf(`#!/bin/sh
cd "$(dirname "$0")" || exit 1
case "$1" in
image) test -e pulled ;;
pull) echo pulling "$2"; echo from the registry >&2; : > pulled ;;
run) test -e pulled || { echo no image; exit 125; }
	case "$*" in *"--pull never"*) echo output ;; esac
	case "$*" in *--rm*) ;; *) echo "$3" > left ;; esac
	exit %d ;;
container) test "$5" = "$(cat left)" && echo "%s" && test -n "%[2]s" ;;
rm) rm -f left ;;
esac
`, code, startedAt)
	if err := os.WriteFile(e, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := container.New(container.Config{Engine: e, Image: "registry.test/private"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := os.Stat(filepath.Join(filepath.Dir(e), "left")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the container stays: %v", err)
		}
	})
	return s
}

func TestOnlyACheckThatStartedHasAnOutcome(t *testing.T) {
	t.Parallel()
	const started = "2026-01-02T03:04:05.6Z"
	for name, c := range map[string]struct {
		code      int
		startedAt string
		ran       bool
	}{
		"pass": {0, started, true}, "fail": {1, started, true}, "126 of the check": {126, started, true}, "127 of the check": {127, started, true},
		"engine failure": {125, started, false}, "126 with no start": {126, "0001-01-01T00:00:00Z", false},
		"127 with no start": {127, "0001-01-01 00:00:00 +0000 UTC", false}, "127 with no answer": {127, "", false}, "127 with an empty answer": {127, " ", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			o, err := stubEngine(t, c.code, c.startedAt).Run(t.Context(), sandbox.Spec{Dir: t.TempDir(), Argv: []string{"true"}, Timeout: time.Minute, Output: &out})
			if (err == nil) != c.ran || c.ran && o != (sandbox.Outcome{ExitCode: c.code}) || out.String() != "output\n" {
				t.Errorf("run = %+v, %v, %q", o, err, out.String())
			}
		})
	}
}

// The init of the engine starts and then misses the command, so only an engine with no init has a container that never starts.
func TestAContainerThatCannotStartIsAnError(t *testing.T) {
	t.Parallel()
	inner := engine(t)
	e := filepath.Join(t.TempDir(), filepath.Base(inner))
	if err := os.WriteFile(e, []byte("#!/bin/sh\nfor a; do shift; test \"$a\" = --init || set -- \"$@\" \"$a\"; done\nexec "+inner+" \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := container.New(container.Config{Engine: e, Image: sandboxtest.Image(t, inner, cmp.Or(os.Getenv("WARD_TEST_IMAGE"), "busybox:1.37"))})
	if err != nil {
		t.Fatal(err)
	}
	o, err := s.Run(t.Context(), sandbox.Spec{Dir: t.TempDir(), Argv: []string{"no-such-command-ward"}, Timeout: time.Minute, Output: io.Discard})
	if err == nil || !strings.Contains(err.Error(), "could not start the container") {
		t.Errorf("a command that the engine cannot start = %+v, %v", o, err)
	}
}

func TestConformance(t *testing.T) {
	t.Parallel()
	e := engine(t)
	image := os.Getenv("WARD_TEST_IMAGE")
	if image == "" {
		image = "busybox:1.37"
	}
	image = sandboxtest.Image(t, e, image)
	sandboxtest.Run(t, sandboxtest.Impl{Isolated: true, Isolation: runnerproto.IsolationContainer, EgressNetwork: sandboxtest.BridgeNetwork(e), New: func(t *testing.T) sandbox.Sandbox {
		s, err := container.New(container.Config{Engine: e, Image: image})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}})
}

func TestAPullThatTakesTheTimeOfTheCheckIsAnError(t *testing.T) {
	t.Parallel()
	e := filepath.Join(t.TempDir(), "engine")
	if err := os.WriteFile(e, []byte("#!/bin/sh\ncase \"$1\" in image) exit 1 ;; pull) exec sleep 600 ;; esac\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := container.New(container.Config{Engine: e, Image: "registry.test/private"})
	if err != nil {
		t.Fatal(err)
	}
	o, err := s.Run(t.Context(), sandbox.Spec{Dir: t.TempDir(), Argv: []string{"true"}, Timeout: 50 * time.Millisecond, Output: io.Discard})
	if err == nil || !strings.Contains(err.Error(), "did not get the image") {
		t.Errorf("run = %+v, %v, want an error and no outcome", o, err)
	}
}
