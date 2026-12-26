package main

import (
	"os"
	"testing"

	"go.majorcontext.com/ward/internal/wardtest"
)

type harness struct{ *wardtest.Harness }

// wardProc has the harness of cmd/ward in h, in front of the plain harness of the embedded Proc.
type wardProc struct {
	*wardtest.Proc
	h *harness
}

func newLandHarness(t *testing.T) *harness {
	t.Helper()
	t.Parallel()
	return &harness{wardtest.NewLand(t)}
}

func (h *harness) startWard(o wardtest.Opts) *wardProc {
	h.T.Helper()
	return &wardProc{h.StartWard(o), h}
}

func TestMain(m *testing.M) {
	if path := os.Getenv(signerKeyEnv); path != "" {
		os.Exit(signAsHelper(path, os.Args[1:]))
	}
	os.Exit(wardtest.Main(m))
}
