// Package sandbox is the seam between a check runner and the place where check code runs. A Sandbox is the only way that
// the runner executes the argv of a check, and every implementation must isolate that argv from the host.
package sandbox

import (
	"context"
	"io"
	"time"

	"go.majorcontext.com/ward/runnerproto"
)

// Spec is one run.
type Spec struct {
	// Dir is a host directory that holds the tree. The argv runs with the root of Dir as its working directory and may write there.
	Dir  string
	Argv []string
	// Timeout is the longest run time. When it passes, the sandbox kills every process that the argv started.
	Timeout time.Duration
	// Cache is an optional host directory. The argv sees it as read-write at the path in the variable WARD_CACHE_DIR, which
	// CacheEnv sets with the Go and XDG cache variables. It never holds the tree.
	Cache string
	// Output receives the standard output and the standard error of the argv, interleaved.
	Output io.Writer
	// Diff is an optional host file that the argv reads, and never writes, at the path in the variable WARD_DIFF_FILE.
	Diff string
	// Env holds more variables of the argv, as NAME=VALUE.
	Env []string
	// Egress, when set, replaces the network of the run and points the argv at a proxy.
	Egress *Egress
}

type Egress struct {
	Network string
	Proxy   string
	// CAFile is an optional bundle of certificate authorities that the argv trusts in place of its own, at the path in
	// SSL_CERT_FILE, so a proxy that ends TLS can be trusted.
	CAFile string
}

// CAMount is the path at which a container sandbox shows Egress.CAFile.
const CAMount = "/ward/egress-ca.pem"

// EgressEnv returns the variables of an egress run whose bundle the argv sees at ca, or no bundle when ca is empty. With
// no proxy it sets the proxy variables empty, which hides a proxy that the image of a run without egress sets.
func EgressEnv(e Egress, ca string) []string {
	env := []string{"HTTPS_PROXY=" + e.Proxy, "HTTP_PROXY=" + e.Proxy, "https_proxy=" + e.Proxy, "http_proxy=" + e.Proxy}
	if ca != "" {
		env = append(env, "SSL_CERT_FILE="+ca, "NODE_EXTRA_CA_CERTS="+ca)
	}
	return env
}

// DiffMount is the path at which a container sandbox shows Spec.Diff.
const DiffMount = "/ward/diff.patch"

// Outcome is how a run ended. A non-zero ExitCode is not an error: the check failed.
type Outcome struct {
	ExitCode int
	TimedOut bool
}

// Sandbox runs a check. Run returns an error only when the sandbox itself fails or when ctx ends before the argv does.
// A missing argv[0] ends with ExitCode 127. When Run returns, no process of the run is left.
type Sandbox interface {
	// Isolation is the level at which Run isolates the argv. It is a property of the implementation: it never changes, and
	// the runner reports it to ward at each poll.
	Isolation() runnerproto.Isolation
	Run(ctx context.Context, spec Spec) (Outcome, error)
	// FillCache copies what the image holds at CacheMount into the empty host directory dir, so that a run whose Cache is dir
	// may read and change all of it. The image does not change. It refuses a cache of more than MaxCacheFiles files and
	// directories or MaxCacheBytes of file bytes.
	FillCache(ctx context.Context, dir string) error
}

const (
	MaxCacheFiles = 1_000_000
	MaxCacheBytes = 8 << 30
)

// CacheMount is the path at which a container sandbox shows Spec.Cache.
const CacheMount = "/cache"

// CacheEnv returns the variables that point the caches of the argv at the cache directory dir as the argv sees it.
func CacheEnv(dir string) []string {
	return []string{"WARD_CACHE_DIR=" + dir, "GOCACHE=" + dir + "/go-build", "GOMODCACHE=" + dir + "/go-mod", "XDG_CACHE_HOME=" + dir + "/xdg"}
}
