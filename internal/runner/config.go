package runner

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"go.majorcontext.com/ward/internal/config"
	"go.majorcontext.com/ward/internal/runner/sandbox"
	"go.majorcontext.com/ward/internal/runner/sandbox/container"
	"go.majorcontext.com/ward/internal/runner/sandbox/gvisor"
	"go.majorcontext.com/ward/runnerproto"
)

// Config is the configuration of `ward runner`, read from the environment.
type Config struct {
	Options     Options
	SandboxKind string
}

// Load reads the configuration from getenv and builds the runner options. SandboxKind is gvisor or container.
// The setting auto means gvisor: the runner fails at start without runsc and never drops to a plain container.
func Load(getenv func(string) string) (Config, error) {
	c := Config{}
	if m := getenv("WARD_RUNNER_MODE"); m != "" && m != "pull" {
		return c, errors.New("WARD_RUNNER_MODE must be pull or absent")
	}
	if getenv("WARD_RUNNER_MOTTE_GRANT_FILE") != "" {
		return c, errors.New("WARD_RUNNER_MOTTE_GRANT_FILE is no longer used: the runner gets a one-minute motte grant from ward for each lease; remove the variable and the grant file")
	}
	required := []string{"WARD_RUNNER_WARD_URL", "WARD_RUNNER_KID", "WARD_RUNNER_KEY_FILE", "WARD_RUNNER_MOTTE_URL", "WARD_RUNNER_IMAGE"}
	for _, name := range required {
		if getenv(name) == "" {
			return c, fmt.Errorf("%s is required", name)
		}
	}
	for _, name := range []string{"WARD_RUNNER_WARD_URL", "WARD_RUNNER_MOTTE_URL"} {
		if u, err := url.Parse(getenv(name)); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return c, fmt.Errorf("%s must be an http or https URL", name)
		}
	}
	key, err := config.ReadPrivateKey(getenv("WARD_RUNNER_KEY_FILE"))
	if err != nil {
		return c, fmt.Errorf("WARD_RUNNER_KEY_FILE: %w", err)
	}
	kid := getenv("WARD_RUNNER_KID")
	conc := 1
	if v := getenv("WARD_RUNNER_CONCURRENCY"); v != "" {
		if conc, err = strconv.Atoi(v); err != nil || conc < 1 {
			return c, errors.New("WARD_RUNNER_CONCURRENCY must be a positive whole number")
		}
	}
	work := getenv("WARD_RUNNER_WORK_DIR")
	if work == "" {
		work = os.TempDir()
	}
	if work, err = filepath.Abs(work); err != nil {
		return c, fmt.Errorf("WARD_RUNNER_WORK_DIR: %w", err)
	}
	engine := getenv("WARD_RUNNER_ENGINE")
	if engine == "" {
		engine = "docker"
	}
	cc := container.Config{Engine: engine, Image: getenv("WARD_RUNNER_IMAGE"), Network: getenv("WARD_RUNNER_NETWORK"), Memory: getenv("WARD_RUNNER_MEMORY")}
	kind, err := resolveSandbox(getenv("WARD_RUNNER_SANDBOX"), gvisor.Available())
	if err != nil {
		return c, err
	}
	sb, err := newSandbox(kind, cc)
	if err != nil {
		return c, err
	}
	c.SandboxKind = string(sb.Isolation())
	fetch := MotteFetcher{URL: getenv("WARD_RUNNER_MOTTE_URL")}
	c.Options = Options{
		WardURL: getenv("WARD_RUNNER_WARD_URL"),
		Token: func(repo string, exp time.Time) (string, error) {
			return runnerproto.MintCheckToken(kid, key, repo, "ward-runner", exp)
		},
		RunnerToken: func(exp time.Time) (string, error) {
			return runnerproto.MintRunnerToken(kid, key, "ward-runner", exp)
		},
		Fetch:       fetch.Fetch,
		Diff:        fetch.Diff,
		Sandbox:     sb,
		Concurrency: conc,
		WorkDir:     work,
		IdleDir:     getenv("WARD_RUNNER_IDLE_DIR"),
	}
	if c.Options.Egress, err = egressConfig(getenv); err != nil {
		return c, err
	}
	if v := getenv("WARD_RUNNER_CACHE_DIR"); v != "" {
		if c.Options.CacheDir, err = filepath.Abs(v); err != nil {
			return c, fmt.Errorf("WARD_RUNNER_CACHE_DIR: %w", err)
		}
	}
	if c.Options.CacheFromImage, err = cacheFromImage(getenv); err != nil {
		return c, err
	}
	if v := getenv("WARD_RUNNER_CHECK_DISK_GB"); v != "" {
		n, err := strconv.ParseInt(v, 10, 32)
		if err != nil || n < 1 {
			return c, errors.New("WARD_RUNNER_CHECK_DISK_GB must be a positive whole number")
		}
		c.Options.CheckDisk = n << 30
	}
	return c, nil
}

// resolveSandbox returns the sandbox kind for the setting of WARD_RUNNER_SANDBOX. The default and auto mean gvisor, the
// default minimum isolation of a repository, so a runner without runsc fails at start. Auto never falls back to a container:
// a weaker sandbox needs the explicit setting container. runsc is the result of gvisor.Available.
func resolveSandbox(setting string, runsc error) (runnerproto.Isolation, error) {
	switch setting {
	case "", "auto", "gvisor":
		if runsc != nil {
			return "", fmt.Errorf("WARD_RUNNER_SANDBOX=%s needs runsc: %w; install it, or set WARD_RUNNER_SANDBOX=container for a repository that allows it", cmpOr(setting, "auto"), runsc)
		}
		return runnerproto.IsolationGVisor, nil
	case "container":
		return runnerproto.IsolationContainer, nil
	}
	return "", fmt.Errorf("WARD_RUNNER_SANDBOX must be auto, gvisor or container, not %q", setting)
}

func cacheFromImage(getenv func(string) string) (bool, error) {
	switch getenv("WARD_RUNNER_CACHE_FROM_IMAGE") {
	case "", "false":
		return false, nil
	case "true":
		if getenv("WARD_RUNNER_CACHE_DIR") == "" {
			return false, errors.New("WARD_RUNNER_CACHE_FROM_IMAGE needs WARD_RUNNER_CACHE_DIR")
		}
		return true, nil
	}
	return false, errors.New("WARD_RUNNER_CACHE_FROM_IMAGE must be true or false")
}

func cmpOr(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func newSandbox(kind runnerproto.Isolation, cc container.Config) (sandbox.Sandbox, error) {
	if kind == runnerproto.IsolationGVisor {
		return gvisor.New(cc)
	}
	return container.New(cc)
}

func egressConfig(getenv func(string) string) (*sandbox.Egress, error) {
	e := sandbox.Egress{Network: getenv("WARD_RUNNER_EGRESS_NETWORK"), Proxy: getenv("WARD_RUNNER_EGRESS_PROXY"), CAFile: getenv("WARD_RUNNER_EGRESS_CA_FILE")}
	switch {
	case e == sandbox.Egress{}:
		return nil, nil
	case e.Network == "" || e.Proxy == "":
		return nil, errors.New("WARD_RUNNER_EGRESS_NETWORK and WARD_RUNNER_EGRESS_PROXY must be set together, and WARD_RUNNER_EGRESS_CA_FILE only with them")
	}
	if e.Network == "none" || e.Network == cmpOr(getenv("WARD_RUNNER_NETWORK"), "none") {
		return nil, errors.New("WARD_RUNNER_EGRESS_NETWORK must be a network of its own, not none and not WARD_RUNNER_NETWORK")
	}
	if u, err := url.Parse(e.Proxy); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("WARD_RUNNER_EGRESS_PROXY must be an http or https URL")
	}
	if e.CAFile != "" {
		if !filepath.IsAbs(e.CAFile) {
			return nil, errors.New("WARD_RUNNER_EGRESS_CA_FILE must be an absolute path")
		}
		if _, err := os.Stat(e.CAFile); err != nil {
			return nil, fmt.Errorf("WARD_RUNNER_EGRESS_CA_FILE: %w", err)
		}
	}
	return &e, nil
}
