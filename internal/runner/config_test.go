package runner

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/majorcontext/ward/internal/keytest"
	"github.com/majorcontext/ward/runnerproto"
)

func TestResolveSandboxNeverDropsToAWeakerSandbox(t *testing.T) {
	t.Parallel()
	missing := errors.New("runsc: not found")
	for _, c := range []struct {
		setting string
		runsc   error
		want    runnerproto.Isolation
		fails   bool
	}{
		{"", nil, runnerproto.IsolationGVisor, false},
		{"auto", nil, runnerproto.IsolationGVisor, false},
		{"auto", missing, "", true},
		{"", missing, "", true},
		{"gvisor", missing, "", true},
		{"container", missing, runnerproto.IsolationContainer, false},
		{"fake", nil, "", true},
	} {
		got, err := resolveSandbox(c.setting, c.runsc)
		if (err != nil) != c.fails || got != c.want {
			t.Errorf("%q with runsc %v: %q, %v; want %q, fails %v", c.setting, c.runsc, got, err, c.want, c.fails)
		}
	}
}

func TestLoadRefusesARunnerKeyThatIsNotMLDSA65(t *testing.T) {
	t.Parallel()
	key := keytest.WriteEd25519PEM(t, filepath.Join(t.TempDir(), "ed.key"))
	env := map[string]string{"WARD_RUNNER_WARD_URL": "http://w", "WARD_RUNNER_KID": "k", "WARD_RUNNER_KEY_FILE": key,
		"WARD_RUNNER_MOTTE_URL": "http://m", "WARD_RUNNER_IMAGE": "img"}
	if _, err := Load(func(k string) string { return env[k] }); err == nil || !strings.HasPrefix(err.Error(), "WARD_RUNNER_KEY_FILE: not an ML-DSA-65") {
		t.Fatalf("err = %v", err)
	}
	env["WARD_RUNNER_MOTTE_GRANT_FILE"] = key
	if _, err := Load(func(k string) string { return env[k] }); err == nil || !strings.HasPrefix(err.Error(), "WARD_RUNNER_MOTTE_GRANT_FILE is no longer used") {
		t.Fatalf("err with a grant file = %v", err)
	}
}
