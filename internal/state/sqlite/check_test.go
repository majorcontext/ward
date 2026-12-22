package sqlite_test

import (
	"path/filepath"
	"testing"

	"go.majorcontext.com/ward/internal/check"
	"go.majorcontext.com/ward/internal/check/checktest"
	"go.majorcontext.com/ward/internal/devicekeytest"
	"go.majorcontext.com/ward/internal/identity/devicekey"
	"go.majorcontext.com/ward/internal/identity/usertoken"
	"go.majorcontext.com/ward/internal/land"
	"go.majorcontext.com/ward/internal/land/landtest"
	"go.majorcontext.com/ward/internal/mirror"
	"go.majorcontext.com/ward/internal/mirror/mirrortest"
	"go.majorcontext.com/ward/internal/state/sqlite"
	"go.majorcontext.com/ward/internal/usertokentest"
)

func open(t *testing.T) *sqlite.Store {
	s, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestCheckStoreConformance(t *testing.T) {
	t.Parallel()
	checktest.Run(t, func(t *testing.T) check.Store { return open(t) })
}

func TestLandStoreConformance(t *testing.T) {
	t.Parallel()
	landtest.Run(t, func(t *testing.T) land.Store { return open(t) })
}

func TestMirrorStoreConformance(t *testing.T) {
	t.Parallel()
	mirrortest.Run(t, func(t *testing.T) mirror.Store { return open(t) })
}

func TestUserTokenStoreConformance(t *testing.T) {
	t.Parallel()
	usertokentest.Run(t, func(t *testing.T) usertoken.Store { return open(t) })
}

func TestKeyStoreConformance(t *testing.T) {
	t.Parallel()
	devicekeytest.Run(t, func(t *testing.T) devicekey.Store { return open(t) })
}
