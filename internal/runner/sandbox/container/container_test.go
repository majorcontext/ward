package container_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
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

func TestTheTextOfAPullIsNotInTheOutput(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	e := filepath.Join(dir, "engine")
	script := `#!/bin/sh
cd "$(dirname "$0")" || exit 1
case "$1" in
image) test -e pulled ;;
pull) echo pulling "$2"; echo from the registry >&2; : > pulled ;;
run) test -e pulled || { echo no image; exit 125; }; case "$*" in *"--pull never"*) echo output ;; esac ;;
esac
`
	if err := os.WriteFile(e, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := container.New(container.Config{Engine: e, Image: "registry.test/private"})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if o, err := s.Run(t.Context(), sandbox.Spec{Dir: dir, Argv: []string{"true"}, Timeout: time.Minute, Output: &out}); err != nil || o != (sandbox.Outcome{}) || out.String() != "output\n" {
		t.Errorf("run = %+v, %v, %q", o, err, out.String())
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
