package runner

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"go.majorcontext.com/motte/signing"
	"go.majorcontext.com/ward/internal/keytest"
	"go.majorcontext.com/ward/internal/runner/sandbox"
	"go.majorcontext.com/ward/runnerproto"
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

func TestEgressConfigNeedsANetworkAndAProxyTogether(t *testing.T) {
	t.Parallel()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, []byte("bundle"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		network, proxy, ca string
		want               *sandbox.Egress
		fails              bool
	}{
		{"", "", "", nil, false},
		{"egress", "http://proxy:3128", "", &sandbox.Egress{Network: "egress", Proxy: "http://proxy:3128"}, false},
		{"egress", "http://proxy:3128", ca, &sandbox.Egress{Network: "egress", Proxy: "http://proxy:3128", CAFile: ca}, false},
		{"egress", "", "", nil, true},
		{"", "http://proxy:3128", "", nil, true},
		{"", "", ca, nil, true},
		{"egress", "proxy:3128", "", nil, true},
		{"egress", "http://proxy:3128", "relative.pem", nil, true},
		{"egress", "http://proxy:3128", ca + ".missing", nil, true},
		{"none", "http://proxy:3128", "", nil, true},
		{"checks", "http://proxy:3128", "", nil, true},
	} {
		env := map[string]string{"WARD_RUNNER_NETWORK": "checks", "WARD_RUNNER_EGRESS_NETWORK": c.network, "WARD_RUNNER_EGRESS_PROXY": c.proxy, "WARD_RUNNER_EGRESS_CA_FILE": c.ca}
		got, err := egressConfig(func(k string) string { return env[k] })
		if (err != nil) != c.fails || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q %q %q: %+v, %v; want %+v, fails %v", c.network, c.proxy, c.ca, got, err, c.want, c.fails)
		}
	}
}

func TestLoadReadsTheCacheSettings(t *testing.T) {
	t.Parallel()
	key, err := signing.Generate()
	if err != nil {
		t.Fatal(err)
	}
	pem, err := key.PEM()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(path, pem, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		value, dir  string
		want, fails bool
	}{{"", "", false, false}, {"false", "", false, false}, {"true", "/c", true, false}, {"true", "", false, true}, {"yes", "/c", false, true}} {
		env := map[string]string{"WARD_RUNNER_WARD_URL": "http://w", "WARD_RUNNER_KID": "k", "WARD_RUNNER_KEY_FILE": path, "WARD_RUNNER_MOTTE_URL": "http://m",
			"WARD_RUNNER_IMAGE": "img", "WARD_RUNNER_ENGINE": "sh", "WARD_RUNNER_SANDBOX": "container", "WARD_RUNNER_CACHE_FROM_IMAGE": c.value, "WARD_RUNNER_CACHE_DIR": c.dir}
		if got, err := Load(func(k string) string { return env[k] }); (err != nil) != c.fails || got.Options.CacheDir != c.dir && !c.fails || got.Options.CacheFromImage != c.want {
			t.Errorf("%q with %q: %v, %v", c.value, c.dir, got.Options.CacheFromImage, err)
		}
	}
}
