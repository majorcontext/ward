// Package wardtest starts ward in the test process, on a motte in memory and a git remote that the process serves.
package wardtest

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.majorcontext.com/motte/api"
	"go.majorcontext.com/motte/client"
	"go.majorcontext.com/motte/grant"
	"go.majorcontext.com/motte/testserver"

	"go.majorcontext.com/motte/signing"

	"go.majorcontext.com/ward/internal/check"
	"go.majorcontext.com/ward/internal/config"
	"go.majorcontext.com/ward/internal/identity/identitytest"
	"go.majorcontext.com/ward/internal/mirror"
	"go.majorcontext.com/ward/internal/serve"
	"go.majorcontext.com/ward/internal/token"
	"go.majorcontext.com/ward/internal/workflow"
)

const (
	MirrorName = "m1"
	remoteUser = "ward-bot"
	remotePass = "s3cret"
	RunnerEnv  = "env1"
	RunnerKid  = "c"
)

// Git runs git in dir with a clean environment and returns its trimmed output.
func Git(t testing.TB, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "HOME="+dir, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// remote is a bare repository served by the test process behind HTTP Basic.
type remote struct {
	t    testing.TB
	Dir  string
	Srv  *httptest.Server
	URL  string
	Pass atomicString
	user string
	gate atomic.Pointer[gate]

	mu      sync.Mutex
	pushes  []string
	refuse  map[string]bool
	orphans int
	logging bool
}

// gate holds the ls-remote requests of the remote until release is closed.
type gate struct {
	entered chan struct{}
	release chan struct{}
}

// Hold makes the next ref listing of the remote wait. It returns the channel that reports the wait and the release.
func (r *remote) Hold() (<-chan struct{}, func()) {
	g := &gate{entered: make(chan struct{}, 8), release: make(chan struct{})}
	r.gate.Store(g)
	return g.entered, func() { r.gate.Store(nil); close(g.release) }
}

type atomicString struct {
	mu sync.Mutex
	s  string
}

func (a *atomicString) Set(s string) { a.mu.Lock(); a.s = s; a.mu.Unlock() }
func (a *atomicString) get() string  { a.mu.Lock(); defer a.mu.Unlock(); return a.s }

func newRemote(t *testing.T) *remote {
	t.Helper()
	root := t.TempDir()
	r := &remote{t: t, Dir: filepath.Join(root, "r.git"), user: remoteUser}
	if err := os.CopyFS(r.Dir, os.DirFS(bareTemplate)); err != nil {
		t.Fatal(err)
	}
	r.Pass.Set(remotePass)
	r.Srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		u, p, ok := req.BasicAuth()
		if !ok || u != r.user || p != r.Pass.get() {
			w.Header().Set("WWW-Authenticate", `Basic realm="r"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if g := r.gate.Load(); g != nil && strings.HasSuffix(req.URL.Path, "/info/refs") {
			g.entered <- struct{}{}
			<-g.release
		}
		r.serveGit(w, req)
	}))
	t.Cleanup(r.Srv.Close)
	r.URL = r.Srv.URL + "/r.git"
	return r
}

// Tip reads the loose ref. It spawns git only when the remote packed its refs, which a test remote never does by itself.
func (r *remote) Tip(ref string) string {
	if sha, err := os.ReadFile(filepath.Join(r.Dir, ref)); err == nil {
		if s := strings.TrimSpace(string(sha)); !strings.HasPrefix(s, "ref:") {
			return s
		}
	} else if _, perr := os.Stat(filepath.Join(r.Dir, "packed-refs")); perr != nil {
		return ""
	}
	cmd := exec.Command("git", "--git-dir", r.Dir, "rev-parse", "--verify", "-q", ref)
	out, _ := cmd.Output()
	return strings.TrimSpace(string(out))
}

func (r *remote) SetRef(ref, commit string) {
	if err := WriteRef(r.Dir, ref, commit); err != nil {
		r.t.Fatal(err)
	}
}

// Orphan makes a commit that no motte ref holds.
func (r *remote) Orphan() string {
	empty := NewObj("tree", nil)
	r.mu.Lock()
	r.orphans++
	n := r.orphans
	r.mu.Unlock()
	c := NewObj("commit", fmt.Appendf(nil, "tree %s\nauthor a <a@example.com> %[2]d +0000\ncommitter a <a@example.com> %[2]d +0000\n\noutside\n", empty.Id, n))
	if err := WriteLoose(r.Dir, []GitObj{empty, c}); err != nil {
		r.t.Fatal(err)
	}
	return c.Id
}

func (r *remote) DeleteRef(ref string) {
	if err := os.Remove(filepath.Join(r.Dir, ref)); err != nil {
		r.t.Fatal(err)
	}
}

func (r *remote) writeHook(script string) {
	if err := os.WriteFile(filepath.Join(r.Dir, "hooks", "pre-receive"), []byte(script), 0o755); err != nil {
		r.t.Fatal(err)
	}
}

// RejectRef makes the remote refuse every push that names ref. A file remote runs the hook, and the HTTP server of the
// remote checks the same set.
func (r *remote) RejectRef(ref string) {
	r.writeHook(fmt.Sprintf("#!/bin/sh\nwhile read old new name; do [ \"$name\" = %q ] && { echo refused >&2; exit 1; }; done\nexit 0\n", ref))
	r.mu.Lock()
	r.refuse = map[string]bool{ref: true}
	r.mu.Unlock()
}

// LogPushes makes the remote record each ref update. PushLog returns the record.
func (r *remote) LogPushes() {
	r.writeHook(fmt.Sprintf("#!/bin/sh\ncat >> %q\n", filepath.Join(r.Dir, "pushes.log")))
	r.mu.Lock()
	r.logging = true
	r.mu.Unlock()
}

func (r *remote) PushLog() string {
	out, _ := os.ReadFile(filepath.Join(r.Dir, "pushes.log"))
	r.mu.Lock()
	defer r.mu.Unlock()
	return string(out) + strings.Join(r.pushes, "")
}

func (r *remote) AllowAll() {
	_ = os.Remove(filepath.Join(r.Dir, "hooks", "pre-receive"))
	r.mu.Lock()
	r.refuse = nil
	r.mu.Unlock()
}

type Harness struct {
	T        *testing.T
	minted   sync.Map
	Motte    *testserver.Server
	Repo     string
	RepoPath string
	Work     string
	Remote   *remote
	DataDir  string
	files    string
	Addr     string
	Secret   string
	notes    chan string
	Cursor   string
	CallerSK *signing.Private
	callerPK signing.Public
	Hist     history

	// Http makes the mirror reach the remote over HTTP, which a test needs for the transport, the credential or a held request.
	// Any other test reaches the remote as a file URL, which starts no helper for HTTP.
	Http bool

	started    bool
	ln         *net.TCPListener
	View       *keepOpen
	motteProxy *httptest.Server
	motteGate  atomic.Pointer[gate]
	// LimitPushes makes the proxy answer 503 to a push of git once PushesLeft pushes passed.
	// HoldLand makes the proxy answer no land of main: it forwards the land, and keeps the reply until the caller leaves.
	HoldLand     atomic.Bool
	LandTimeouts atomic.Int64
	// SlowLeft object reads of motte wait SlowFor in the proxy. A negative SlowFor waits until the caller leaves.
	SlowLeft atomic.Int64
	SlowFor  atomic.Int64
	// LogHook sees each log line of ward.
	LogHook     atomic.Pointer[func(string)]
	LandRecord  chan struct{}
	LandBodies  []string
	Grants      []SeenGrant
	LimitPushes atomic.Bool
	PushesLeft  atomic.Int64
	Mu          sync.Mutex
	counts      map[string]int
}

// New is a harness with a motte of its own and a git remote.
func New(t *testing.T) *Harness {
	t.Helper()
	return Build(t, startMotte(t), newRemote(t))
}

// NewDelivering is a harness with a motte that delivers its events to the subscriptions by itself.
func NewDelivering(t *testing.T) *Harness {
	t.Helper()
	return Build(t, startMotte(t, testserver.WithRun()), newRemote(t))
}

// NewLand is a harness for a test that needs no mirror. It shares the one motte of the package and makes no remote.
// Each test has a repository of its own on that motte, and no such test reads the events of motte or its subscriptions.
func NewLand(t *testing.T) *Harness {
	t.Helper()
	return Build(t, sharedMotte, nil)
}

// Build is a harness on the given motte. A nil remote means that the harness has no mirror.
func Build(t *testing.T, motte *testserver.Server, rem *remote) *Harness {
	t.Helper()
	h := &Harness{T: t, Motte: motte, Remote: rem, DataDir: t.TempDir(), files: t.TempDir(),
		Secret: strings.Repeat("h", 32), notes: make(chan string, 4096), counts: map[string]int{}, LandRecord: make(chan struct{}, 4)}
	h.CallerSK = callerKey()
	h.callerPK = h.CallerSK.Public()
	if err := os.WriteFile(filepath.Join(h.DataDir, "state.db"), stateTemplate, 0o644); err != nil {
		t.Fatal(err)
	}
	path, err := h.OperatorClient().CreateRepo(t.Context(), "widgets", "o1")
	if err != nil {
		t.Fatal(err)
	}
	h.RepoPath, h.Repo = path, "native:"+path
	h.Work = t.TempDir()
	u := strings.Replace(h.Motte.URL, "http://", "http://git:"+h.Motte.WriteGrant(t, h.Repo)+"@", 1) + "/git/native/" + path + ".git"
	if err := os.CopyFS(h.Work, os.DirFS(WorkTemplate)); err != nil {
		t.Fatal(err)
	}
	cfg, err := os.OpenFile(filepath.Join(h.Work, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(cfg, "[remote \"origin\"]\n\turl = %s\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n", u)
	if err != nil || cfg.Close() != nil {
		t.Fatal("write the remote of the working clone")
	}
	return h
}

func (h *Harness) Note(kind, _ string) {
	h.Mu.Lock()
	h.counts[kind]++
	h.Mu.Unlock()
	select {
	case h.notes <- kind:
	default:
	}
}

func (h *Harness) Count(kind string) int {
	h.Mu.Lock()
	defer h.Mu.Unlock()
	return h.counts[kind]
}

// WaitFor returns when cond holds. It re-checks after each unit of work that ward reports.
func (h *Harness) WaitFor(what string, cond func() bool) {
	h.T.Helper()
	timeout := time.After(20 * time.Second) //lint:allow wallclock a wait on another process that no bubble holds
	for !cond() {
		select {
		case <-h.notes:
		case <-timeout:
			h.T.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (h *Harness) Git(args ...string) string { return Git(h.T, h.Work, args...) }

// GitCommit adds a commit to the working clone and returns it.
func (h *Harness) GitCommit(file, content string) string {
	h.T.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(h.Work, file)), 0o755); err != nil {
		h.T.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.Work, file), []byte(content), 0o644); err != nil {
		h.T.Fatal(err)
	}
	h.Git("add", file)
	h.Git("commit", "-q", "-m", "edit "+file)
	return h.head()
}

// head returns the commit of the current branch of the working clone. It reads the loose ref, because git has no
// reason to pack the refs of a clone that lives for one test, and a spawn of git costs more than the read.
func (h *Harness) head() string {
	h.T.Helper()
	ref, err := os.ReadFile(filepath.Join(h.Work, ".git", "HEAD"))
	if name, ok := strings.CutPrefix(strings.TrimSpace(string(ref)), "ref: "); err == nil && ok {
		if sha, err := os.ReadFile(filepath.Join(h.Work, ".git", name)); err == nil {
			return strings.TrimSpace(string(sha))
		}
	}
	return h.Git("rev-parse", "HEAD")
}

// Push writes a motte ref: force sets the leading plus of the refspec. An empty commit deletes.
func (h *Harness) Push(ref, commit string, force bool) {
	h.T.Helper()
	if _, ok := h.Hist.Files[commit]; ok {
		h.swap(ref, commit)
		return
	}
	plus := ""
	if force {
		plus = "+"
	}
	h.Git("push", "-q", "origin", plus+commit+":refs/heads/"+ref)
}

func (h *Harness) DeleteRef(ref string) {
	h.T.Helper()
	mc := h.MergeClient()
	cur, err := mc.Ref(h.T.Context(), ref)
	if err != nil {
		h.T.Fatal(err)
	}
	if err := mc.DeleteRef(h.T.Context(), ref, cur.Generation); err != nil {
		h.T.Fatal(err)
	}
}

func (h *Harness) Cached(key string, mint func() string) string {
	if v, ok := h.minted.Load(key); ok {
		return v.(string)
	}
	v, _ := h.minted.LoadOrStore(key, mint())
	return v.(string)
}

func (h *Harness) ReadClient() *client.Client {
	return h.Motte.Client(h.Cached("read", func() string { return h.Motte.ReadGrant(h.T, h.Repo) }))
}

func (h *Harness) MergeClient() *client.Client {
	return h.Motte.Client(h.Cached("merge", func() string { return h.Motte.MergeGrant(h.T, h.Repo) }))
}

func (h *Harness) OperatorClient() *client.Client {
	return h.Motte.Client(h.Cached("operator", func() string { return h.Motte.OperatorGrant(h.T) }))
}

func (h *Harness) Token(scope token.Scope, repo string) string { return h.TokenAs("c", scope, repo) }

func (h *Harness) TokenAs(kid string, scope token.Scope, repo string) string {
	return h.Cached("token/"+kid+"/"+string(scope)+"/"+repo, func() string {
		tok, err := token.Signer{Kid: kid, Key: h.CallerSK}.Mint(token.Claims{Scope: scope, Repo: repo, Exp: time.Now().Add(10 * time.Minute).Unix()})
		if err != nil {
			h.T.Fatal(err)
		}
		return tok
	})
}

// callerKey is the one caller key of the package: the tests tell callers apart by kid and scope, never by this key.
var callerKey = sync.OnceValue(func() *signing.Private {
	k, err := signing.Generate()
	if err != nil {
		panic(err)
	}
	return k
})

// pollClock is the wall clock with a short bound for a long poll, so a test does not wait up to a bound to see a change.
type pollClock struct{}

func (pollClock) Now() time.Time { return time.Now() }

func (pollClock) After(d time.Duration) <-chan time.Time {
	if d <= check.PollEvery {
		d = 50 * time.Millisecond
	}
	return time.After(d) //lint:allow wallclock the clock of a test that has no fake clock
}

// Runner is a fake runner that asks a ward for checks.
type Runner interface {
	Attach(h *Harness, url string)
}

type Opts struct {
	Env map[string]string
	// Required is the WARD_REQUIRED_CHECKS text with %s for the repository, or empty.
	Required string
	Waived   string
	Egress   []string
	Refs     []string
	Prune    bool
	Budget   string
	Ttl      string
	Clock    mirror.Clock
	Drive    workflow.Factory
	// Relative gives ward a data directory and a credential file under the working directory of the test, as relative paths.
	Relative bool
	// Proxied sends ward to motte through a proxy that HoldMotte can hold.
	Proxied bool
	NoWait  bool
	// App makes the mirror take its credential from a GitHub App installation at this fake.
	App *fakeGitHub
	// Seed sets seed on the mirror. SeedObjects lowers the object limit of one seed push.
	Seed        bool
	SeedObjects string
	// SeedInflated lowers the inflated byte limit of one seed push.
	SeedInflated string
	// Runner is the runner of the repository of the harness.
	Runner Runner
	// PullKids makes the repository of the harness a pull repository that these runner kids serve, at pullMin isolation.
	PullKids []string
	pullMin  string
	// NoMirror starts ward with no mirror, and so with no remote work and no wait for a reconcile.
	NoMirror bool
	// ReadBudget sets the time limit of a read of motte by a land.
	ReadBudget time.Duration
	// Oidc turns on OIDC identities, signed by this issuer, for the users of the domain dev.test on the repository of the harness.
	Oidc *identitytest.Issuer
	// OidcHeader is the header that carries the JWT. Empty means Authorization.
	OidcHeader string
	Observe    func(event, name string) error
	Parent     context.Context
	Failing    bool
	DiffMax    string
}

type Proc struct {
	H     *Harness
	URL   string
	Stop  func()
	Err   error
	Ended <-chan struct{}
}

func (h *Harness) WriteFile(name, content string) string {
	p := filepath.Join(h.files, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		h.T.Fatal(err)
	}
	return p
}

// StartWard runs ward in the process, on the data directory of the harness. It returns when ward has registered its
// subscription and, on the first start, has reconciled the mirror.
func (h *Harness) StartWard(o Opts) *Proc {
	h.T.Helper()
	if o.Refs == nil {
		o.Refs = []string{"feature/*"}
	}
	seed := PemOf(h.T, h.Motte.Operator.Key.(*signing.Private))
	var keys []map[string]any
	for _, kid := range []string{"c", "c2", "c3"} {
		keys = append(keys, map[string]any{"kid": kid, "key": h.callerPK.String(), "scopes": []string{"read", "operator", "land", "check", "runner", "lands:read"}})
	}
	trusted, _ := json.Marshal(keys)
	dataDir, credFile := h.DataDir, h.credFile()
	if o.Relative {
		dir, err := os.MkdirTemp(".", "rel-")
		if err != nil {
			h.T.Fatal(err)
		}
		h.T.Cleanup(func() { _ = os.RemoveAll(dir) })
		dataDir = filepath.Join(dir, "data")
		credFile = filepath.Join(dir, "cred")
		if err := os.WriteFile(credFile, []byte(remotePass+"\n"), 0o600); err != nil {
			h.T.Fatal(err)
		}
	}
	entry := mirror.Entry{Name: MirrorName, Repo: h.Repo, Remote: "https://remote.invalid/r.git", Refs: o.Refs,
		Username: remoteUser, CredentialFile: credFile, PruneUnknown: o.Prune, Seed: o.Seed}
	githubAPI := ""
	if o.App != nil {
		entry.Username, entry.CredentialFile = "", ""
		entry.GitHubApp = &mirror.GitHubApp{AppID: appID, InstallationID: installationID, KeyFile: o.App.keyFile}
		githubAPI = o.App.srv.URL
	}
	entries, _ := json.Marshal([]mirror.Entry{entry})
	if o.NoMirror {
		entries = nil
	}
	runners := ""
	if o.Runner != nil {
		raw, _ := json.Marshal([]check.Runner{{Repo: h.Repo, Kids: []string{RunnerKid}, Env: RunnerEnv, EgressChecks: o.Egress}})
		runners = string(raw)
	}
	if o.PullKids != nil {
		raw, _ := json.Marshal([]check.Runner{{Repo: h.Repo, Kids: o.PullKids, MinIsolation: o.pullMin, Env: RunnerEnv}})
		runners = string(raw)
	}
	motteURL := h.Motte.URL
	if o.Proxied {
		motteURL = h.Proxy().URL
	}
	ln := h.listen()
	h.Addr = ln.Addr().String()
	env := map[string]string{
		"WARD_DATA_DIR": dataDir, "WARD_MOTTE_URL": motteURL, "WARD_MOTTE_KID": "cp",
		"WARD_MOTTE_KEY_FILE": h.WriteFile("motte.key", seed), "WARD_PUBLIC_URL": "http://" + h.Addr,
		"WARD_HOOK_SECRET_FILE": h.WriteFile("hook.secret", h.Secret+"\n"), "WARD_TRUSTED_KEYS": string(trusted),
		"WARD_MIRRORS": string(entries), "WARD_RUNNERS": runners, "WARD_GITHUB_API_URL": githubAPI, "WARD_CLONE_DISK_BUDGET": o.Budget, "WARD_CLONE_IDLE_TTL": o.Ttl,
		"WARD_LAND_REFS": "main,other", "WARD_SEED_MAX_OBJECTS": o.SeedObjects, "WARD_SEED_MAX_INFLATED_BYTES": o.SeedInflated,
		"WARD_DIFF_MAX_ENTRIES": o.DiffMax,
	}
	if o.Waived != "" {
		env["WARD_WAIVED_CHECKS"] = strings.ReplaceAll(o.Waived, "%s", h.Repo)
	}
	maps.Copy(env, o.Env)
	if o.Required != "" {
		env["WARD_REQUIRED_CHECKS"] = strings.ReplaceAll(o.Required, "%s", h.Repo)
	}
	if o.Oidc != nil {
		rules, _ := json.Marshal([]map[string]any{{"principals": []string{"@dev.test"}, "repos": []string{h.Repo}}})
		env["WARD_OIDC_ISSUER"], env["WARD_OIDC_AUDIENCE"], env["WARD_OIDC_KEYS_URL"], env["WARD_OIDC_RULES"] = "https://idp.example.test", "aud1", o.Oidc.URL, string(rules)
		env["WARD_OIDC_HEADER"] = o.OidcHeader
	}
	adjust := func(c *config.Config) {
		if len(c.Mirror.Mirrors) > 0 {
			c.Mirror.Mirrors[0].Remote = "file://" + h.Remote.Dir
			if h.Http || o.App != nil || o.Relative {
				c.Mirror.Mirrors[0].Remote = h.Remote.URL
			}
		}
		c.Mirror.Askpass = askpassBin
		c.Land.ReadBudget = o.ReadBudget
	}
	ctx, cancel := context.WithCancel(cmp.Or(o.Parent, h.T.Context()))
	done := make(chan error, 1)
	before, reconciles := h.Count("init"), h.Count("reconcile")
	first := !h.started
	h.started = true
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		done <- serve.Run(ctx, func(k string) string { return env[k] }, ln, mirror.Options{Drive: o.Drive, Clock: cmp.Or[mirror.Clock](o.Clock, pollClock{}), Done: h.Note, Logger: slog.New(slog.NewTextHandler(testLog{h.T, &h.LogHook}, nil))}, adjust, o.Observe)
	}()
	p := &Proc{H: h, URL: "http://" + h.Addr, Ended: ended}
	var once sync.Once
	p.Stop = func() {
		once.Do(func() {
			cancel()
			p.Err = <-done
			if p.Err != nil && !o.Failing {
				h.T.Errorf("ward stopped with %v", p.Err)
			}
			http.DefaultClient.CloseIdleConnections()
		})
	}
	h.T.Cleanup(p.Stop)
	if o.Runner != nil {
		o.Runner.Attach(h, p.URL)
	}
	if o.NoWait || o.NoMirror {
		return p
	}
	h.WaitFor("ward to start", func() bool { return h.Count("init") > before })
	if first {
		h.WaitFor("the first reconcile", func() bool { return h.Count("reconcile") > reconciles })
	}
	return p
}

func (h *Harness) credFile() string { return h.WriteFile("remote.cred", remotePass+"\n") }

// listen returns a view of the one listener of the harness. ward closes the listener that it serves on, so the view stops
// accepting at Close and leaves the socket open: the port is never released and bound again, and a restart keeps its address.
func (h *Harness) listen() net.Listener {
	if h.ln == nil {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			h.T.Fatal(err)
		}
		h.ln = ln.(*net.TCPListener)
		h.T.Cleanup(func() { _ = ln.Close() })
	}
	_ = h.ln.SetDeadline(time.Time{})
	h.View = &keepOpen{TCPListener: h.ln}
	return h.View
}

type keepOpen struct {
	*net.TCPListener
	Closed atomic.Bool
}

func (k *keepOpen) Accept() (net.Conn, error) {
	c, err := k.TCPListener.Accept()
	if k.Closed.Load() {
		if err == nil {
			_ = c.Close()
		}
		return nil, net.ErrClosed
	}
	return c, err
}

func (k *keepOpen) Close() error {
	k.Closed.Store(true)
	return k.TCPListener.SetDeadline(time.Unix(1, 0))
}

func (p *Proc) Do(method, path, tok string, body []byte, hdr map[string]string) (int, []byte) {
	p.H.T.Helper()
	req, err := http.NewRequestWithContext(p.H.T.Context(), method, p.URL+path, bytes.NewReader(body))
	if err != nil {
		p.H.T.Fatal(err)
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		p.H.T.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

type RefView struct {
	Ref, State, Pushed, Failure, Message string
	Attempts                             int
}

type mirrorView struct {
	Name, Repo, State string
	Refs              []RefView
}

func (p *Proc) Status() mirrorView {
	p.H.T.Helper()
	code, body := p.Do("GET", "/v1/mirrors/"+MirrorName, p.H.Token(token.ScopeOperator, ""), nil, nil)
	if code != 200 {
		p.H.T.Fatalf("status = %d %s", code, body)
	}
	var v struct {
		Name, Repo, State string
		Refs              []struct {
			Ref, State, Pushed, Failure, Message string
			Attempts                             int
		}
	}
	if err := json.Unmarshal(body, &v); err != nil {
		p.H.T.Fatal(err)
	}
	out := mirrorView{Name: v.Name, Repo: v.Repo, State: v.State}
	for _, r := range v.Refs {
		out.Refs = append(out.Refs, RefView(r))
	}
	return out
}

func (v mirrorView) Ref(name string) (RefView, bool) {
	for _, r := range v.Refs {
		if r.Ref == name {
			return r, true
		}
	}
	return RefView{}, false
}

// Metric returns the value of a series of /metrics, such as `ward_hook_events_total{result="repeat"}`.
func (p *Proc) Metric(series string) float64 {
	p.H.T.Helper()
	_, body := p.Do("GET", "/metrics", "", nil, nil)
	for line := range strings.Lines(string(body)) {
		if rest, ok := strings.CutPrefix(line, series+" "); ok {
			v, _ := strconv.ParseFloat(strings.TrimSpace(rest), 64)
			return v
		}
	}
	return 0
}

func (h *Harness) Sign(body []byte) string {
	mac := hmac.New(sha256.New, []byte(h.Secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func (p *Proc) Deliver(ev api.Event) int {
	p.H.T.Helper()
	body, _ := json.Marshal(ev)
	code, _ := p.Do("POST", "/v1/hooks/motte", "", body, map[string]string{api.HeaderSignature: p.H.Sign(body),
		api.HeaderPartition: strconv.Itoa(ev.Partition), api.HeaderSequence: strconv.FormatInt(ev.Seq, 10)})
	return code
}

// Events reads the events that motte holds after the relay cursor and moves the cursor to the head.
func (h *Harness) Events() []api.Event {
	h.T.Helper()
	var all []api.Event
	for {
		evs, cur, err := h.OperatorClient().Events(h.T.Context(), h.Cursor, 1000)
		if err != nil {
			h.T.Fatal(err)
		}
		h.Cursor = cur
		if len(evs) == 0 {
			return all
		}
		all = append(all, evs...)
	}
}

// Relay delivers every event that motte holds after the relay cursor, as motte would: signed, in order for each partition.
func (h *Harness) Relay(p *Proc) []api.Event {
	h.T.Helper()
	evs := h.Events()
	for _, ev := range evs {
		if code := p.Deliver(ev); code != http.StatusNoContent {
			h.T.Fatalf("delivery of %s seq %d answered %d", ev.Ref, ev.Seq, code)
		}
	}
	return evs
}

// Skip moves the relay cursor to the head and delivers nothing: the events are lost to ward.
func (h *Harness) Skip() []api.Event { return h.Events() }

type FakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []fakeTimer
	onAdd  func()
	Ticks  chan struct{}
	Polls  atomic.Int64
}

type fakeTimer struct {
	at   time.Time
	ch   chan time.Time
	d    time.Duration
	poll bool
}

func NewFakeClock(onAdd func()) *FakeClock { return &FakeClock{now: time.Now(), onAdd: onAdd} }

func (c *FakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *FakeClock) After(d time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	if d <= 0 {
		ch <- c.Now()
		return ch
	}
	c.mu.Lock()
	poll := d <= check.PollEvery
	if poll {
		c.Polls.Add(1)
	}
	c.timers = append(c.timers, fakeTimer{at: c.now.Add(d), ch: ch, d: d, poll: poll})
	c.mu.Unlock()
	c.onAdd()
	if poll {
		time.AfterFunc(25*time.Millisecond, func() { c.fire(ch) }) //lint:allow wallclock the bound of a long poll also ticks in real time, so a poll needs no advance of the fake clock
	}
	return ch
}

func (c *FakeClock) fire(ch chan time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(c.timers)
	c.timers = slices.DeleteFunc(c.timers, func(t fakeTimer) bool { return t.ch == ch })
	if len(c.timers) == n {
		return
	}
	select {
	case ch <- c.now:
	default:
	}
}

func (c *FakeClock) WaitPolls(t *testing.T, n int64) {
	t.Helper()
	for c.Polls.Load() < n {
		select {
		case <-c.Ticks:
		case <-time.After(20 * time.Second): //lint:allow wallclock a wait on a goroutine that no bubble holds
			t.Fatal("the long poll did not arm its timer")
		}
	}
}

func (c *FakeClock) Pending() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, t := range c.timers {
		if t.d != time.Minute { // the sweep of the land queues always waits
			n++
		}
	}
	return n
}

func (c *FakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	rest := c.timers[:0]
	for _, t := range c.timers {
		if c.now.Before(t.at) {
			rest = append(rest, t)
		} else {
			select {
			case t.ch <- c.now:
			default:
			}
		}
	}
	c.timers = rest
}

func GitErr(dir string, args ...string) error {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "HOME="+dir, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	return cmd.Run()
}

type testLog struct {
	t    testing.TB
	hook *atomic.Pointer[func(string)]
}

func (l testLog) Write(b []byte) (int, error) {
	l.t.Log(strings.TrimSpace(string(b)))
	if f := l.hook.Load(); f != nil {
		(*f)(string(b))
	}
	return len(b), nil
}

// Proxy starts a reverse proxy in front of motte. HoldMotte makes it hold the subscription listing.
func (h *Harness) Proxy() *httptest.Server {
	if h.motteProxy != nil {
		return h.motteProxy
	}
	target, _ := url.Parse(h.Motte.URL)
	rp := httputil.NewSingleHostReverseProxy(target)
	h.motteProxy = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.Mu.Lock()
		h.Grants = append(h.Grants, SeenGrant{r.Method, r.URL.Path, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")})
		h.Mu.Unlock()
		if g := h.motteGate.Load(); g != nil && r.URL.Path == "/v1/subscriptions" {
			g.entered <- struct{}{}
			<-g.release
		}
		if strings.Contains(r.URL.Path, "/files/") && h.SlowLeft.Add(-1) >= 0 {
			d := time.Duration(h.SlowFor.Load())
			if d < 0 {
				<-r.Context().Done()
				return
			}
			select {
			case <-time.After(d): //lint:allow wallclock a delay in a proxy that the client budget measures on the wall clock
			case <-r.Context().Done():
				return
			}
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/lands") {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			if bytes.Contains(body, []byte(`"ref":"main"`)) {
				h.Mu.Lock()
				h.LandBodies = append(h.LandBodies, string(body))
				h.Mu.Unlock()
				if h.LandTimeouts.Add(-1) >= 0 {
					rp.ServeHTTP(httptest.NewRecorder(), r)
					w.WriteHeader(http.StatusGatewayTimeout)
					_, _ = io.WriteString(w, `{"error":{"code":"vcs_land_timeout","message":"slow","details":{}}}`)
					return
				}
				if h.HoldLand.Load() {
					rp.ServeHTTP(httptest.NewRecorder(), r)
					h.LandRecord <- struct{}{}
					<-r.Context().Done()
					return
				}
			}
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git-receive-pack") && h.LimitPushes.Load() && h.PushesLeft.Add(-1) < 0 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		rp.ServeHTTP(w, r)
	}))
	h.T.Cleanup(h.motteProxy.Close)
	return h.motteProxy
}

func (h *Harness) HoldMotte() (<-chan struct{}, func()) {
	h.Proxy()
	g := &gate{entered: make(chan struct{}, 8), release: make(chan struct{})}
	h.motteGate.Store(g)
	return g.entered, func() { h.motteGate.Store(nil); close(g.release) }
}

// HasTimer reports whether a timer is waiting for d from the fake now.
func (c *FakeClock) HasTimer(d time.Duration) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, t := range c.timers {
		if t.at.Equal(c.now.Add(d)) && !t.poll {
			return true
		}
	}
	return false
}

// SeenGrant is a request that ward sent to motte through the proxy, with its bearer grant.
type SeenGrant struct{ Method, Path, Token string }

// Claims returns the claims of the grant. It checks no signature.
func (g SeenGrant) Claims(t testing.TB) grant.Claims {
	t.Helper()
	parts := strings.Split(g.Token, ".")
	raw, err := base64.RawURLEncoding.DecodeString(parts[len(parts)-2])
	var c grant.Claims
	if err != nil || json.Unmarshal(raw, &c) != nil {
		t.Fatalf("grant of %s %s is not readable: %v", g.Method, g.Path, err)
	}
	return c
}

func MustGenerate(t testing.TB) *signing.Private {
	t.Helper()
	k, err := signing.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func PemOf(t testing.TB, k *signing.Private) string {
	t.Helper()
	p, err := k.PEM()
	if err != nil {
		t.Fatal(err)
	}
	return string(p)
}
