package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.majorcontext.com/motte/api"
	"go.majorcontext.com/motte/client"
	"go.majorcontext.com/motte/signing"

	"go.majorcontext.com/ward/internal/identity/identitytest"
	"go.majorcontext.com/ward/internal/token"
	"go.majorcontext.com/ward/internal/wardtest"
	"go.majorcontext.com/ward/internal/workflow"
	"go.majorcontext.com/ward/internal/workflow/local"
)

// branchFrom commits file on top of base and pushes it as ref.
func (h *harness) branchFrom(base, ref, file, content string) string {
	h.T.Helper()
	c := h.CommitOn(base, h.With(base, file, content), "edit "+file)
	h.Push(ref, c, false)
	return c
}

// seedMain adds a.txt on top of the main that motte made with the repository and returns the new main.
func (h *harness) seedMain() string {
	h.T.Helper()
	base := h.CommitOn(h.mainTip(), map[string]string{"a.txt": "base\n"}, "edit a.txt")
	h.Push("main", base, false)
	return base
}

// protectMain makes main a protected ref, so only a merge grant moves it.
func (h *harness) protectMain() {
	h.T.Helper()
	if err := h.OperatorClient().SetProtectedRefs(h.T.Context(), h.Repo, []string{"main"}); err != nil {
		h.T.Fatal(err)
	}
}

func (h *harness) landToken(repo string) string { return h.Token(token.ScopeLand, repo) }

// fetchAll makes the remote-tracking refs of the working tree match the refs of motte.
func (h *harness) fetchAll() {
	h.T.Helper()
	h.Git("fetch", "-q", "origin", "+refs/heads/*:refs/remotes/origin/*")
}

// histBase returns the merge base of two refs of motte whose commits come from the in-memory history, so that no git
// process runs. It returns "" when the first-parent chains of the history do not meet.
func (h *harness) histBase(branch, ref string) string {
	seen := map[string]bool{}
	for _, name := range []string{branch, ref} {
		r, err := h.ReadClient().Ref(h.T.Context(), name)
		if err != nil {
			return ""
		}
		for c := r.Commit; c != ""; c = h.Hist.Parent[c] {
			if _, ok := h.Hist.Files[c]; !ok || (seen[c] && name == branch) {
				break
			}
			if name == ref && seen[c] {
				return c
			}
			seen[c] = name == branch
			if h.Hist.Parent[c] == c {
				break
			}
		}
	}
	return ""
}

func (h *harness) motteBase(branch, ref string) string {
	a, err := h.ReadClient().Ref(h.T.Context(), branch)
	b, err2 := h.ReadClient().Ref(h.T.Context(), ref)
	if err != nil || err2 != nil {
		return ""
	}
	if bases, err := h.ReadClient().MergeBase(h.T.Context(), a.Commit, b.Commit); err == nil && len(bases) > 0 {
		return bases[0]
	}
	return ""
}

func (h *harness) landBody(branch string, extra map[string]any) []byte {
	m := map[string]any{"repo": h.Repo, "branch": branch}
	for k, v := range extra {
		m[k] = v
	}
	if _, ok := m["base"]; !ok {
		ref, _ := m["ref"].(string)
		if ref == "" {
			ref = "main"
		}
		if base := h.histBase(branch, ref); base != "" {
			m["base"] = base
		} else {
			m["base"] = h.motteBase(branch, ref)
		}
	}
	b, _ := json.Marshal(m)
	return b
}

func TestLandRebasesABranchOntoAProtectedMainAndRefusesOtherTokens(t *testing.T) {
	traceInMemory()
	h := newLandHarness(t)
	p := h.startWard(wardtest.Opts{NoMirror: true})
	base := h.seedMain()
	feature := h.branchFrom(base, "feature/x", "c.txt", "from the branch\n")
	h.branchFrom(base, "main", "b.txt", "from main\n")
	h.protectMain()
	h.Git("fetch", "-q", "origin", "feature/x")
	if wardtest.GitErr(h.Work, "push", "-q", "origin", feature+":refs/heads/main") == nil {
		t.Fatal("a write grant moved the protected main")
	}

	for name, tok := range map[string]string{"read": h.Token(token.ScopeRead, h.Repo), "check": h.checkToken(h.Repo), "land for another repo": h.landToken("native:other"), "none": ""} {
		want := http.StatusForbidden
		if tok == "" {
			want = http.StatusUnauthorized
		}
		if code, body := p.Do("POST", "/v1/lands", tok, h.landBody("feature/x", nil), nil); code != want {
			t.Fatalf("%s: status = %d %s, want %d", name, code, body, want)
		}
	}
	if code, body := p.Do("POST", "/v1/lands", h.landToken(h.Repo), h.landBody("feature/x", map[string]any{"extra": 1}), nil); code != http.StatusBadRequest {
		t.Fatalf("unknown field: status = %d %s", code, body)
	}
	if main, _ := h.ReadClient().Ref(t.Context(), "main"); main.Commit == feature {
		t.Fatal("a refused token landed the branch")
	}

	queued := h.postLand(p, "", "feature/x", map[string]any{"delete_branch": true})
	got := h.awaitLand(p, queued.ID, "landed")
	h.checkLandSpans(queued.ID)
	main, err := h.ReadClient().Ref(t.Context(), "main")
	if err != nil {
		t.Fatal(err)
	}
	if got.Ref != "main" || got.Tip != main.Commit || got.Generation != main.Generation || got.FastForward || len(got.Checks) != 0 ||
		len(got.Commits) != 1 || got.Commits[0].Old != feature || got.Commits[0].New != got.Tip || !got.BranchDeleted || got.Error != nil {
		t.Fatalf("answer = %+v, main = %+v", got, main)
	}
	h.Git("fetch", "-q", "origin", "main")
	for file, want := range map[string]string{"a.txt": "base", "b.txt": "from main", "c.txt": "from the branch"} {
		if out := h.Git("show", "FETCH_HEAD:"+file); out != want {
			t.Fatalf("%s at the new tip = %q, want %q", file, out, want)
		}
	}
	if _, err := h.ReadClient().Ref(t.Context(), "feature/x"); !errors.Is(err, client.ErrNotFound) {
		t.Fatalf("branch after delete_branch: %v", err)
	}
	if _, err := h.ReadClient().Ref(t.Context(), "refs/ward/candidates/"+queued.ID); !errors.Is(err, client.ErrNotFound) {
		t.Fatalf("candidate ref after the land: %v", err)
	}
}

func TestLandKeepsABranchThatALandMayTarget(t *testing.T) {
	h := newLandHarness(t)
	p := h.startWard(wardtest.Opts{NoMirror: true})
	base := h.seedMain()
	h.branchFrom(base, "other", "c.txt", "c\n")
	h.protectMain()
	got := h.awaitLand(p, h.postLand(p, "", "other", map[string]any{"delete_branch": true}).ID, "landed")
	if got.BranchDeleted {
		t.Fatal("ward deleted a branch that WARD_LAND_REFS names")
	}
	if _, err := h.ReadClient().Ref(t.Context(), "other"); err != nil {
		t.Fatalf("branch after the land: %v", err)
	}
}

func TestLandKeepsAProtectedBranch(t *testing.T) {
	h := newLandHarness(t)
	p := h.startWard(wardtest.Opts{NoMirror: true})
	base := h.seedMain()
	h.branchFrom(base, "release/x", "c.txt", "c\n")
	if err := h.OperatorClient().SetProtectedRefs(t.Context(), h.Repo, []string{"main", "release/*"}); err != nil {
		t.Fatal(err)
	}
	if got := h.awaitLand(p, h.postLand(p, "", "release/x", map[string]any{"delete_branch": true}).ID, "landed"); got.BranchDeleted {
		t.Fatal("ward deleted a protected branch")
	}
	if _, err := h.ReadClient().Ref(t.Context(), "release/x"); err != nil {
		t.Fatalf("branch after the land: %v", err)
	}
}

func TestLandFindsTheBaseItselfWithoutOneAndUsesTheBaseThatTheCallerSends(t *testing.T) {
	h := newLandHarness(t)
	warned := make(chan struct{}, 4)
	hook := func(line string) {
		if strings.Contains(line, "land without a base") {
			warned <- struct{}{}
		}
	}
	h.LogHook.Store(&hook)
	p := h.startWard(wardtest.Opts{NoMirror: true})
	base := h.seedMain()
	h.branchFrom(base, "feature/x", "c.txt", "c\n")
	other := h.branchFrom(base, "feature/y", "d.txt", "d\n")
	h.protectMain()
	post := func(branch string) landState {
		raw, _ := json.Marshal(map[string]any{"repo": h.Repo, "branch": branch})
		code, body := p.Do("POST", "/v1/lands", h.landToken(h.Repo), raw, nil)
		var l landState
		if code != http.StatusAccepted || json.Unmarshal(body, &l) != nil {
			t.Fatalf("post = %d %s", code, body)
		}
		return l
	}
	for name, bad := range map[string]string{"short": "abc123", "upper case": strings.Repeat("A", 40)} {
		raw, _ := json.Marshal(map[string]string{"repo": h.Repo, "branch": "feature/x", "base": bad})
		if code, body := p.Do("POST", "/v1/lands", h.landToken(h.Repo), raw, nil); code != http.StatusBadRequest {
			t.Errorf("%s: status = %d %s, want 400", name, code, body)
		}
	}

	old := h.awaitLand(p, post("feature/x").ID, "landed")
	select {
	case <-warned:
	default:
		t.Error("a land without a base logged no line about it")
	}
	if old.Error != nil || old.Tip == "" {
		t.Fatalf("land without a base = %+v", old)
	}
	raw, _ := json.Marshal(map[string]string{"repo": h.Repo, "branch": "feature/y", "base": other})
	if code, body := p.Do("POST", "/v1/lands", h.landToken(h.Repo), raw, nil); code != http.StatusBadRequest || !strings.Contains(string(body), "land_invalid") {
		t.Fatalf("land with a base that the range does not reach = %d %s: the base of the caller must be used unchanged, and motte refuses it", code, body)
	}
}

func TestLandRefusesAtEnqueueAChangeThatIsTooLargeForOneLand(t *testing.T) {
	h := newLandHarness(t)
	p := h.startWard(wardtest.Opts{NoMirror: true})
	base := h.seedMain()
	tip := h.ChainOn(base, map[string]string{"a.txt": "base\n"}, 1001)
	h.Push("feature/big", tip, false)
	h.branchFrom(base, "feature/small", "c.txt", "c\n")
	code, body := p.Do("POST", "/v1/lands", h.landToken(h.Repo), h.landBody("feature/big", nil), nil)
	if code != http.StatusBadRequest || !strings.Contains(string(body), "land_invalid") {
		t.Fatalf("a range of 1001 commits: status = %d %s, want 400 land_invalid", code, body)
	}
	if code, body := p.Do("POST", "/v1/lands", h.landToken(h.Repo), h.landBody("feature/small", nil), nil); code != http.StatusAccepted {
		t.Fatalf("a small change: status = %d %s", code, body)
	}
}

func TestLandOfABranchThatALandDeletedNamesThatLand(t *testing.T) {
	h := newLandHarness(t)
	p := h.startWard(wardtest.Opts{NoMirror: true})
	h.branchFrom(h.seedMain(), "feature/x", "c.txt", "c\n")
	h.protectMain()
	first := h.awaitLand(p, h.postLand(p, "", "feature/x", map[string]any{"delete_branch": true}).ID, "landed")
	again := h.awaitLand(p, h.postLand(p, "", "feature/x", nil).ID, "failed")
	want := "the branch does not exist; land " + first.ID + " landed it and deleted it at "
	if again.Error.Code != "land_invalid" || !strings.HasPrefix(again.Error.Message, want) {
		t.Fatalf("land again = %+v, want land_invalid %q", again.Error, want)
	}
	if at := strings.TrimPrefix(again.Error.Message, want); !strings.HasSuffix(at, "Z") {
		t.Fatalf("time of the message %q, want UTC", at)
	} else if _, err := time.Parse(time.RFC3339, at); err != nil {
		t.Fatalf("time of the message: %v", err)
	}
}

func TestLandGrantsNameOnlyTheRefThatTheCallMoves(t *testing.T) {
	h := newLandHarness(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Proxied: true})
	base := h.seedMain()
	h.branchFrom(base, "feature/x", "c.txt", "c\n")
	h.protectMain()
	h.awaitLand(p, h.postLand(p, "", "feature/x", map[string]any{"delete_branch": true}).ID, "landed")

	h.Mu.Lock()
	seen := slices.Clone(h.Grants)
	h.Mu.Unlock()
	var landToken, deleteToken string
	for _, g := range seen {
		c := g.Claims(t)
		moves := g.Method == http.MethodPost && (strings.HasSuffix(g.Path, "/lands") || strings.HasSuffix(g.Path, "/lands:trial"))
		del := g.Method == http.MethodDelete && strings.Contains(g.Path, "/refs/")
		switch {
		case moves && !slices.Equal(c.Refs, []string{"main"}), del && !slices.Equal(c.Refs, []string{"feature/x"}):
			t.Errorf("%s %s: grant refs = %q", g.Method, g.Path, c.Refs)
		case !moves && !del && len(c.Refs) != 0:
			t.Errorf("%s %s: a grant that moves no ref names refs %q", g.Method, g.Path, c.Refs)
		}
		if moves && strings.HasSuffix(g.Path, "/lands") {
			landToken = g.Token
		}
		if del {
			deleteToken = g.Token
		}
	}
	if landToken == "" || deleteToken == "" {
		t.Fatalf("saw no land call or no delete: %v", seen)
	}
	h.branchFrom(h.mainTip(), "feature/y", "d.txt", "d\n")
	y, err := h.ReadClient().Ref(t.Context(), "feature/y")
	if err != nil {
		t.Fatal(err)
	}
	for name, tok := range map[string]string{"land grant": landToken, "delete grant": deleteToken} {
		moved := h.Motte.Client(tok)
		if _, err := moved.SwapRef(t.Context(), "feature/y", y.Generation, base); err == nil {
			t.Errorf("the %s of ward moved feature/y", name)
		}
	}
}

func TestLandRefusesToReadALandWithTheWrongTokenOrId(t *testing.T) {
	h := newLandHarness(t)
	p := h.startWard(wardtest.Opts{NoMirror: true})
	base := h.seedMain()
	h.branchFrom(base, "feature/x", "c.txt", "c\n")
	l := h.postLand(p, "", "feature/x", nil)
	for name, c := range map[string]struct {
		tok  string
		id   string
		want int
	}{
		"no token":      {"", l.ID, http.StatusUnauthorized},
		"read token":    {h.Token(token.ScopeRead, h.Repo), l.ID, http.StatusForbidden},
		"check token":   {h.checkToken(h.Repo), l.ID, http.StatusForbidden},
		"other repo":    {h.landToken("native:other"), l.ID, http.StatusForbidden},
		"unknown id":    {h.landToken(h.Repo), "nope", http.StatusNotFound},
		"wait too long": {h.landToken(h.Repo), l.ID + "?wait=61", http.StatusBadRequest},
	} {
		if code, _ := p.landGet(c.tok, c.id, ""); code != c.want {
			t.Errorf("%s: status = %d, want %d", name, code, c.want)
		}
	}
}

func TestLandReportsAConflictWithItsPathsAndLeavesTheRefAlone(t *testing.T) {
	h := newLandHarness(t)
	p := h.startWard(wardtest.Opts{NoMirror: true})
	base := h.seedMain()
	h.branchFrom(base, "feature/bad", "a.txt", "branch edit\n")
	moved := h.branchFrom(base, "main", "a.txt", "main edit\n")
	h.protectMain()
	l := h.postLand(p, "", "feature/bad", nil)
	failed := h.awaitLand(p, l.ID, "failed")
	paths, _ := failed.Error.Details["paths"].([]any)
	if failed.Error.Code != "land_conflict" || len(paths) != 1 || paths[0] != "a.txt" {
		t.Fatalf("error = %+v", failed.Error)
	}
	if h.mainTip() != moved {
		t.Fatal("a conflict moved main")
	}
	if _, err := h.ReadClient().Ref(t.Context(), "refs/ward/candidates/"+l.ID); !errors.Is(err, client.ErrNotFound) {
		t.Fatalf("candidate ref after a conflict: %v", err)
	}
}

func TestLandCommandPrintsTheCommitMappingAndFailsOnConflict(t *testing.T) {
	h := newLandHarness(t)
	p := h.startWard(wardtest.Opts{NoMirror: true})
	base := h.seedMain()
	clean := h.branchFrom(base, "feature/clean", "c.txt", "c\n")
	bad := h.branchFrom(base, "feature/bad", "a.txt", "branch edit\n")
	moved := h.branchFrom(base, "main", "a.txt", "main edit\n")
	h.protectMain()

	env := map[string]string{"WARD_URL": "http://" + h.Addr, "WARD_KID": "c",
		"WARD_KEY_FILE": h.WriteFile("caller.key", wardtest.PemOf(t, h.CallerSK))}
	run := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		code := runLand(t.Context(), args, func(k string) string { return env[k] }, time.Now, &out, &errOut)
		return code, out.String(), errOut.String()
	}

	h.fetchAll()
	code, out, errOut := run("-C", h.Work, h.Repo, "feature/clean")
	main, _ := h.ReadClient().Ref(t.Context(), "main")
	if code != 0 || errOut != "" || !strings.Contains(out, "tip "+main.Commit+"\n") || !strings.Contains(out, clean+" -> "+main.Commit+"\n") {
		t.Fatalf("clean land: exit %d\nstdout: %s\nstderr: %s", code, out, errOut)
	}
	if !strings.HasSuffix(out, "\nbranch deleted\n") || strings.Count(out, "branch deleted\n") != 1 {
		t.Fatalf("want the branch deletion line once, got %q", out)
	}
	if main.Commit == moved {
		t.Fatal("the land did not move main")
	}

	code, out, errOut = run("-C", h.Work, h.Repo, "feature/bad")
	if code != 1 || !strings.HasPrefix(out, "land ") || !strings.HasSuffix(out, "\nqueued\n") || strings.Count(out, "\n") != 2 || !strings.Contains(errOut, "land_conflict") || !strings.Contains(errOut, "\na.txt\n") {
		t.Fatalf("conflicting land: exit %d\nstdout: %s\nstderr: %s", code, out, errOut)
	}
	if after, _ := h.ReadClient().Ref(t.Context(), "main"); after.Commit != main.Commit {
		t.Fatal("a conflict moved main")
	}
	if br, _ := h.ReadClient().Ref(t.Context(), "feature/bad"); br.Commit != bad {
		t.Fatal("a conflict changed the branch")
	}

	if code, _, errOut := run("--bogus", h.Repo, "feature/bad"); code != 2 {
		t.Fatalf("usage error: exit %d, %s", code, errOut)
	}
	h.branchFrom(base, "feature/nogit", "d.txt", "d\n")
	device, op := wardtest.MustGenerate(t), h.Token(token.ScopeOperator, "")
	reg, _ := json.Marshal(map[string]any{"principal": "dev@example.test", "public_key": device.Public().String(), "class": "file", "scopes": []string{"land"}, "repos": []string{h.Repo}})
	if code, body := p.Do("POST", "/v1/keys", op, reg, nil); code != http.StatusCreated {
		t.Fatalf("register the device key = %d %s", code, body)
	}
	env["WARD_KEY_FILE"], env["WARD_SIGNER"] = "", signerCommand(h.WriteFile("device.key", wardtest.PemOf(t, device)))
	if code, out, errOut := run("-C", t.TempDir(), h.Repo, "feature/nogit"); code != 0 || errOut != "" || !strings.Contains(out, "\nlanded feature/nogit") {
		t.Fatalf("land without a git tree: exit %d\nstdout: %s\nstderr: %s", code, out, errOut)
	}

	var trail api.AuditPage
	_, body := p.Do("GET", "/v1/audit?repo="+h.Repo, op, nil, nil)
	if json.Unmarshal(body, &trail) != nil || len(trail.Entries) != 3 || trail.Entries[0].Principal != "dev@example.test" || trail.Entries[2].Principal != "c" {
		t.Errorf("audit = %s, want the person of the signer and the kid of the key file", body)
	}

	env["WARD_SIGNER"] = "false"
	if code, _, errOut := run("-C", h.Work, h.Repo, "feature/bad"); code != 2 || !strings.Contains(errOut, "false") {
		t.Fatalf("a signer that fails: exit %d, %s", code, errOut)
	}
	env["WARD_SIGNER"] = ""
	if code, _, errOut := run("-C", h.Work, h.Repo, "feature/bad"); code != 2 || !slices.Contains(strings.Fields(errOut), "WARD_TOKEN,") {
		t.Fatalf("no credential: exit %d, %s", code, errOut)
	}
}

func TestLandRepeatsItsCallAfterARestartAndAcceptsTheFirstResult(t *testing.T) {
	h := newLandHarness(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Proxied: true})
	base := h.seedMain()
	feature := h.branchFrom(base, "feature/x", "c.txt", "c\n")
	h.branchFrom(base, "main", "b.txt", "b\n")
	h.protectMain()
	h.HoldLand.Store(true)
	l := h.postLand(p, "main", "feature/x", nil)
	<-h.LandRecord
	p.Stop()
	if h.mainTip() == base {
		t.Fatal("motte did not record the land before the restart")
	}
	h.HoldLand.Store(false)

	p = h.startWard(wardtest.Opts{NoMirror: true, Proxied: true})
	done := h.awaitLand(p, l.ID, "landed")
	if done.Tip != h.mainTip() || len(done.Commits) != 1 || done.Commits[0].Old != feature || done.Commits[0].New != done.Tip {
		t.Fatalf("land = %+v, main = %s", done, h.mainTip())
	}
	h.Mu.Lock()
	defer h.Mu.Unlock()
	if len(h.LandBodies) != 2 || h.LandBodies[0] != h.LandBodies[1] || !strings.Contains(h.LandBodies[0], `"id":"`+l.ID+`-1"`) {
		t.Fatalf("land calls = %q: the repeat must carry the same id and values", h.LandBodies)
	}
}

func TestLandRepeatsTheSameCallWhenMotteAnswersWithATimeoutAfterItLanded(t *testing.T) {
	h := newLandHarness(t)
	clk := wardtest.NewFakeClock(func() { h.Note("timer", "") })
	p := h.startWard(wardtest.Opts{NoMirror: true, Proxied: true, Clock: clk})
	base := h.seedMain()
	h.branchFrom(base, "feature/x", "c.txt", "c\n")
	h.LandTimeouts.Store(8)
	l := h.postLand(p, "main", "feature/x", nil)
	for range 8 {
		h.WaitFor("the pause before the repeat", func() bool { return clk.HasTimer(2 * time.Second) })
		clk.Advance(2 * time.Second)
	}
	h.awaitLand(p, l.ID, "landed")
	h.Mu.Lock()
	defer h.Mu.Unlock()
	if len(slices.Compact(slices.Clone(h.LandBodies))) != 1 || !strings.Contains(h.LandBodies[0], `"id":"`+l.ID+`-1"`) {
		t.Fatalf("land calls = %q: every repeat must carry the same id and values", h.LandBodies)
	}
}

func TestLandOfARepositoryWithItsHomeElsewhereIsRefusedOnceAndNamesTheHome(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	target, _ := url.Parse(h.Motte.URL)
	rp := httputil.NewSingleHostReverseProxy(target)
	type refusal struct{ method, path, details string }
	var now atomic.Pointer[refusal]
	var refused atomic.Int64
	motte := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c := now.Load(); c != nil && r.Method == c.method && strings.Contains(r.URL.Path+"$", c.path) {
			refused.Add(1)
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"error":{"code":"vcs_home_elsewhere","message":"moved","details":`+c.details+`}}`)
			return
		}
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(motte.Close)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run, Env: map[string]string{"WARD_MOTTE_URL": motte.URL}})
	base := h.seedChecked(diffChecks)
	h.branchFrom(base, "feature/x", "c.txt", "c\n")
	for _, c := range []struct {
		at            refusal
		home, message string
		// reads counts the refused requests: ward reads the ref when it accepts a land and when it judges it.
		reads int64
	}{
		{refusal{"GET", "/refs/main$", `{}`}, "", "the home of the repository is another server: land the change there", 2},
		{refusal{"GET", "/vcs/trees/", `{"home":"east"}`}, "east", `the home of the repository is the server "east": land the change there`, 1},
		{refusal{"POST", "/lands$", `{"home":"east"}`}, "east", `the home of the repository is the server "east": land the change there`, 1},
	} {
		now.Store(&c.at)
		refused.Store(0)
		id := h.postLand(p, "main", "feature/x", nil).ID
		if c.at.method == "POST" {
			p.answer(run.next(), "pass", "ok")
		}
		l := h.awaitLand(p, id, "failed")
		home, _ := l.Error.Details["home"].(string)
		if l.Error.Code != "home_elsewhere" || l.Error.Message != c.message || home != c.home || refused.Load() != c.reads {
			t.Errorf("%s %s: land = %+v after %d refusals, want %d", c.at.method, c.at.path, l.Error, refused.Load(), c.reads)
		}
	}
}

// coldLand sets up a land that needs the merge base walk, and delays the first object reads of motte.
func (h *harness) coldLand(budget time.Duration, reads int64, delay time.Duration) (*wardProc, landState) {
	h.T.Helper()
	p := h.startWard(wardtest.Opts{NoMirror: true, Proxied: true, ReadBudget: budget})
	base := h.seedMain()
	h.branchFrom(base, "feature/x", "c.txt", "c\n")
	h.branchFrom(base, "main", "b.txt", "b\n")
	h.protectMain()
	h.SlowFor.Store(int64(delay))
	h.SlowLeft.Store(reads)
	return p, h.postLand(p, "main", "feature/x", nil)
}

func TestLandSucceedsWhenOneReadOfMotteIsSlowButWithinItsBudget(t *testing.T) {
	h := newLandHarness(t)
	p, l := h.coldLand(time.Second, 1, 300*time.Millisecond)
	if got := h.awaitLand(p, l.ID, "landed"); got.Error != nil {
		t.Fatalf("land = %+v", got)
	}
}

func TestLandFailsWithLandTimeoutWhenMotteReadsNeverEndInTime(t *testing.T) {
	h := newLandHarness(t)
	p, l := h.coldLand(40*time.Millisecond, 1000, -1)
	got := h.awaitLand(p, l.ID, "failed")
	if got.Error == nil || got.Error.Code != "land_timeout" {
		t.Fatalf("land = %+v, want the error land_timeout", got)
	}
}

func TestLandAcceptsAnOIDCIdentityOnItsRepositoryOnly(t *testing.T) {
	h := newLandHarness(t)
	iss := identitytest.NewIssuer(t, "k1")
	p := h.startWard(wardtest.Opts{NoMirror: true, Oidc: iss})
	base := h.seedMain()
	h.branchFrom(base, "feature/x", "c.txt", "c\n")
	jwt := func(email string) string {
		return iss.Sign(t, map[string]any{"iss": "https://idp.example.test", "aud": "aud1", "email": email, "email_verified": true, "exp": time.Now().Add(time.Hour).Unix()})
	}
	dev := jwt("dev@dev.test")
	if code, body := p.Do("POST", "/v1/lands", jwt("dev@other.test"), h.landBody("feature/x", nil), nil); code != http.StatusUnauthorized {
		t.Fatalf("an identity that no rule lists: status = %d %s", code, body)
	}
	if code, body := p.Do("POST", "/v1/lands", dev, h.landBody("feature/x", map[string]any{"repo": "native:other"}), nil); code != http.StatusUnauthorized {
		t.Fatalf("a repository that no rule lists: status = %d %s", code, body)
	}
	code, body := p.Do("POST", "/v1/lands", dev, h.landBody("feature/x", nil), nil)
	var l landState
	if code != http.StatusAccepted || json.Unmarshal(body, &l) != nil || l.ID == "" {
		t.Fatalf("land by an OIDC identity = %d %s", code, body)
	}
	for path, want := range map[string]int{"/v1/lands/" + l.ID: http.StatusOK, "/v1/lands/nope": http.StatusUnauthorized, "/v1/mirrors": http.StatusUnauthorized, "/v1/tokens": http.StatusUnauthorized} {
		if code, _ := p.Do("GET", path, dev, nil, nil); code != want {
			t.Errorf("GET %s by an OIDC identity: status = %d, want %d", path, code, want)
		}
	}
}

func TestLandSendsTheAccessTokenInTheHeaderOfAProxyAndNoBearer(t *testing.T) {
	t.Parallel()
	iss := identitytest.NewIssuer(t, "k1")
	jwt := iss.Sign(t, map[string]any{"iss": "https://idp.example.test", "aud": "aud1", "email": "dev@dev.test", "email_verified": true, "exp": time.Now().Add(time.Hour).Unix()})
	for header, env := range map[string]map[string]string{"cf-access-token": {}, "X-Edge-Jwt": {"WARD_ACCESS_HEADER": "X-Edge-Jwt"}} {
		t.Run(header, func(t *testing.T) {
			h := newLandHarness(t)
			p := h.startWard(wardtest.Opts{NoMirror: true, Oidc: iss, OidcHeader: header})
			base := h.seedMain()
			h.branchFrom(base, "feature/x", "c.txt", "c\n")
			env["WARD_URL"], env["WARD_ACCESS_TOKEN"] = p.URL, jwt
			h.fetchAll()
			var out, errOut bytes.Buffer
			if code := runLand(t.Context(), []string{"-C", h.Work, h.Repo, "feature/x"}, func(k string) string { return env[k] }, time.Now, &out, &errOut); code != 0 {
				t.Fatalf("exit %d\nstdout: %s\nstderr: %s", code, out.String(), errOut.String())
			}
		})
	}
}

func TestOperatorIssuesAUserTokenThatLandsUntilRevoked(t *testing.T) {
	h := newLandHarness(t)
	p := h.startWard(wardtest.Opts{NoMirror: true})
	base := h.seedMain()
	h.branchFrom(base, "feature/x", "c.txt", "c\n")
	op := h.Token(token.ScopeOperator, "")
	create := func(tok string, body map[string]any) (int, []byte) {
		raw, _ := json.Marshal(body)
		return p.Do("POST", "/v1/tokens", tok, raw, nil)
	}
	grant := map[string]any{"principal": "dev@example.test", "scope": "land", "repos": []string{h.Repo}}
	for name, tok := range map[string]string{"none": "", "land": h.landToken(h.Repo)} {
		if code, _ := create(tok, grant); code != http.StatusUnauthorized && code != http.StatusForbidden {
			t.Errorf("issue with %s token: status = %d, want a refusal", name, code)
		}
	}
	if code, _ := create(op, map[string]any{"principal": "dev@example.test", "scope": "operator", "repos": []string{h.Repo}}); code != http.StatusBadRequest {
		t.Errorf("a token with the scope operator: status = %d, want 400", code)
	}
	for _, ttl := range []int{-1, 86401} {
		if code, _ := create(op, map[string]any{"principal": "dev@example.test", "scope": "land", "repos": []string{h.Repo}, "ttl_seconds": ttl}); code != http.StatusBadRequest {
			t.Errorf("a token with ttl_seconds %d: status = %d, want 400", ttl, code)
		}
	}
	code, body := create(op, grant)
	var made struct {
		Token     string `json:"token"`
		UserToken struct {
			ID      string
			Created time.Time `json:"created_at"`
			Expires time.Time `json:"expires_at"`
		} `json:"user_token"`
	}
	if code != http.StatusCreated || json.Unmarshal(body, &made) != nil || made.Token == "" {
		t.Fatalf("issue = %d %s", code, body)
	}
	if life := made.UserToken.Expires.Sub(made.UserToken.Created); life != 24*time.Hour {
		t.Errorf("a token with no ttl_seconds lives %v, want 24h", life)
	}
	if code, _ := create(made.Token, grant); code != http.StatusUnauthorized {
		t.Errorf("issue with a user token: status = %d, want 401", code)
	}
	if code, _ := p.Do("POST", "/v1/lands", made.Token, h.landBody("feature/x", map[string]any{"repo": "native:other"}), nil); code != http.StatusUnauthorized {
		t.Errorf("land on an unlisted repository: status = %d, want 401", code)
	}
	for _, path := range []string{"/v1/lands", "/v1/checks?tree=" + base} {
		if code, body := p.Do("GET", path, made.Token, nil, nil); code != http.StatusBadRequest || !strings.Contains(string(body), "repo is required") {
			t.Errorf("GET %s with no repo = %d %s, want 400 that asks for repo", path, code, body)
		}
	}
	if code, body := p.Do("POST", "/v1/lands", made.Token, h.landBody("feature/x", nil), nil); code != http.StatusAccepted {
		t.Fatalf("land by a user token = %d %s", code, body)
	}
	if code, body := p.Do("GET", "/v1/tokens", op, nil, nil); code != http.StatusOK || !strings.Contains(string(body), made.UserToken.ID) || strings.Contains(string(body), made.Token) {
		t.Errorf("list = %d %s, want the id and never the token", code, body)
	}
	if code, _ := p.Do("DELETE", "/v1/tokens/"+made.UserToken.ID, op, nil, nil); code != http.StatusNoContent {
		t.Fatalf("revoke: status = %d", code)
	}
	if code, _ := p.Do("POST", "/v1/lands", made.Token, h.landBody("feature/x", nil), nil); code != http.StatusUnauthorized {
		t.Errorf("land by a revoked token: status = %d, want 401", code)
	}
	env := map[string]string{"WARD_URL": p.URL, "WARD_TOKEN": op}
	var out, errOut bytes.Buffer
	if code := runToken(t.Context(), []string{"create", "--principal", "dev@example.test", "--repo", h.Repo}, func(k string) string { return env[k] }, time.Now, &out, &errOut); code != 0 || !strings.HasPrefix(out.String(), "wdu_") {
		t.Errorf("ward token create: exit %d, stdout %q, stderr %q", code, out.String(), errOut.String())
	}
	if code := runToken(t.Context(), []string{"create", "--principal", "dev@example.test", "--repo", h.Repo, "--ttl", "25h"}, func(k string) string { return env[k] }, time.Now, &out, &errOut); code != 2 {
		t.Errorf("ward token create --ttl 25h: exit %d, want 2", code)
	}
}

func TestLandRefusesARefThatNoPatternNamesAndAnswersARepeatOfAnID(t *testing.T) {
	h := newLandHarness(t)
	p := h.startWard(wardtest.Opts{NoMirror: true})
	base := h.seedChecked(`{"checks":[]}`)
	h.branchFrom(base, "feature/x", "c.txt", "c\n")
	h.branchFrom(base, "feature/y", "d.txt", "d\n")
	post := func(extra map[string]any) (int, landState, string) {
		extra["base"] = base
		code, body := p.Do("POST", "/v1/lands", h.landToken(h.Repo), h.landBody("feature/x", extra), nil)
		var l landState
		_ = json.Unmarshal(body, &l)
		return code, l, string(body)
	}
	if code, _, body := post(map[string]any{"ref": "release/1"}); code != http.StatusForbidden || !strings.Contains(body, "ref_not_allowed") {
		t.Fatalf("a ref that no pattern names: %d %s", code, body)
	}
	first := h.postLand(p, "main", "feature/x", map[string]any{"id": "retry-0001"})
	if first.ID != "retry-0001" {
		t.Fatalf("land id = %q, want the id of the caller", first.ID)
	}
	if code, again, body := post(map[string]any{"ref": "main", "id": "retry-0001"}); code != http.StatusAccepted || again.ID != first.ID {
		t.Fatalf("a repeat of the id: %d %s", code, body)
	}
	h.awaitLand(p, first.ID, "landed")
	if code, _, body := post(map[string]any{"ref": "other", "id": "retry-0001"}); code != http.StatusConflict || !strings.Contains(body, "land_id_in_use") {
		t.Fatalf("the id with another ref: %d %s", code, body)
	}
	for _, id := range []string{"bad id", "short", "release.1", "-leading-dash", strings.Repeat("x", 49)} {
		if code, _, body := post(map[string]any{"id": id}); code != http.StatusBadRequest {
			t.Fatalf("the id %q: %d %s", id, code, body)
		}
	}
	edge := h.postLand(p, "main", "feature/y", map[string]any{"id": "A" + strings.Repeat("_-", 23) + "z"})
	h.awaitLand(p, edge.ID, "landed")
}

func TestLandRefusesANameThatIsNoBranch(t *testing.T) {
	h := newLandHarness(t)
	p := h.startWard(wardtest.Opts{NoMirror: true})
	h.branchFrom(h.seedMain(), "refs/tags/v1", "c.txt", "c\n")
	for _, c := range []struct{ field, name string }{
		{"branch", "refs/tags/v1"}, {"branch", "refs/heads/feature/x"}, {"branch", ".."}, {"branch", "a/../b"}, {"branch", "a/./b"},
		{"branch", "/a"}, {"branch", "a//b"}, {"branch", "a b"}, {"branch", "a\nb"}, {"branch", "a\u0085b"}, {"branch", "a*"}, {"branch", "x.lock/a"}, {"branch", strings.Repeat("x", 256)},
		{"ref", "main/.."}, {"ref", strings.Repeat("x", 256)},
	} {
		body := map[string]any{c.field: c.name, "delete_branch": true}
		if code, out := p.Do("POST", "/v1/lands", h.landToken(h.Repo), h.landBody("feature/x", body), nil); code != http.StatusBadRequest || !strings.Contains(string(out), "invalid_body") {
			t.Errorf("%s %.40q: %d %s", c.field, c.name, code, out)
		}
	}
	if _, err := h.ReadClient().Ref(t.Context(), "refs/tags/v1"); err != nil {
		t.Errorf("the tag: %v", err)
	}
	h.postLand(p, "", strings.Repeat("x", 255), nil)
}

func TestLandRefusesALandOverTheLimitOfItsKey(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run, Env: map[string]string{"WARD_LAND_MAX_OPEN": "2"}})
	base := h.seedChecked(unitChecks)
	for _, b := range []string{"a", "b", "c"} {
		h.branchFrom(base, "feature/"+b, b+".txt", b+"\n")
	}
	first := h.postLand(p, "main", "feature/a", map[string]any{"id": "first-land"})
	req := run.next()
	h.postLand(p, "main", "feature/b", nil)
	if code, out := p.Do("POST", "/v1/lands", h.landToken(h.Repo), h.landBody("feature/c", nil), nil); code != http.StatusTooManyRequests || !strings.Contains(string(out), "too_many_lands") {
		t.Fatalf("a land over the limit = %d %s", code, out)
	}
	if code, out := p.Do("POST", "/v1/lands", h.landToken(h.Repo), h.landBody("feature/a", map[string]any{"ref": "main", "id": "first-land"}), nil); code != http.StatusAccepted {
		t.Fatalf("a repeat of an open land = %d %s", code, out)
	}
	raw, _ := json.Marshal(map[string]any{"principal": "c", "scope": "land", "repos": []string{h.Repo}})
	_, out := p.Do("POST", "/v1/tokens", h.Token(token.ScopeOperator, ""), raw, nil)
	var person struct{ Token string }
	_ = json.Unmarshal(out, &person)
	if code, out := p.Do("POST", "/v1/lands", person.Token, h.landBody("feature/c", nil), nil); code != http.StatusAccepted {
		t.Fatalf("a land of a person with the text of the key = %d %s", code, out)
	}
	p.answer(req, "pass", "ok")
	h.awaitLand(p, first.ID, "landed")
	h.postLand(p, "main", "feature/c", nil)
}

func TestAnOperatorEndsALandAndTheLandsOfARevokedKey(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	base := h.seedChecked(unitChecks)
	for _, b := range []string{"a", "b", "c", "d"} {
		h.branchFrom(base, "feature/"+b, b+".txt", b+"\n")
	}
	op, device := h.Token(token.ScopeOperator, ""), wardtest.MustGenerate(t)
	kid := signing.KeyID("dk_", device.Public())
	body, _ := json.Marshal(map[string]any{"principal": "dev@example.test", "public_key": device.Public().String(), "class": "file", "scopes": []string{"land"}, "repos": []string{h.Repo}})
	if code, out := p.Do("POST", "/v1/keys", op, body, nil); code != http.StatusCreated {
		t.Fatalf("register a key = %d %s", code, out)
	}
	tok, err := token.Signer{Kid: kid, Key: device}.Mint(token.Claims{Scope: token.ScopeLand, Repo: h.Repo, Exp: time.Now().Add(time.Minute).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	a := h.postLand(p, "main", "feature/a", nil)
	h.awaitLand(p, a.ID, "checking")
	b, d := h.postLand(p, "main", "feature/b", nil), h.postLand(p, "main", "feature/d", nil)
	var c landState
	if code, out := p.Do("POST", "/v1/lands", tok, h.landBody("feature/c", nil), nil); code != http.StatusAccepted || json.Unmarshal(out, &c) != nil {
		t.Fatalf("land with the device key = %d %s", code, out)
	} else if !strings.Contains(string(out), `"lands_before":3`) {
		t.Errorf("land behind three open lands = %s", out)
	}
	if _, out := p.Do("GET", "/v1/lands/"+a.ID, h.landToken(h.Repo), nil, nil); strings.Contains(string(out), "lands_before") {
		t.Errorf("a land in checks = %s", out)
	}
	if code, out := p.Do("DELETE", "/v1/lands/"+b.ID, h.landToken(h.Repo), nil, nil); code != http.StatusForbidden {
		t.Fatalf("cancel with a land token = %d %s", code, out)
	}
	cancel := func(id string) (int, string) {
		env := map[string]string{"WARD_URL": p.URL, "WARD_TOKEN": op}
		var out bytes.Buffer
		code := runLand(t.Context(), []string{"--cancel", id}, func(k string) string { return env[k] }, time.Now, &out, &out)
		return code, out.String()
	}
	for range 2 {
		if code, out := cancel(b.ID); code != 0 || out != "canceled "+b.ID+"\n" {
			t.Fatalf("ward land --cancel = %d %q", code, out)
		}
		if l := h.awaitLand(p, b.ID, "failed"); l.Error.Code != "land_canceled" {
			t.Fatalf("the canceled land = %+v", l.Error)
		}
	}
	if code, out := p.Do("DELETE", "/v1/keys/"+kid, op, nil, nil); code != http.StatusNoContent {
		t.Fatalf("revoke = %d %s", code, out)
	}
	if l := h.awaitLand(p, c.ID, "failed"); l.Error.Code != "key_revoked" {
		t.Fatalf("the land of the revoked key = %+v", l.Error)
	}
	for _, l := range []landState{a, d} {
		p.answer(run.next(), "pass", "ok")
		h.awaitLand(p, l.ID, "landed")
	}
	if code, out := cancel(a.ID); code != 1 || !strings.Contains(out, "it is landed") {
		t.Fatalf("cancel of a landed land = %d %q", code, out)
	}
	if code, _ := cancel("no-such-land"); code != 1 {
		t.Fatalf("cancel of an unknown land = %d", code)
	}
}

func TestLandsRunWhileTheMirrorCannotReachMotteAtStart(t *testing.T) {
	t.Parallel()
	h := &harness{wardtest.New(t)}
	entered, release := h.HoldMotte()
	p := h.startWard(wardtest.Opts{Proxied: true, NoWait: true})
	t.Cleanup(release)
	select {
	case <-entered:
	case <-time.After(20 * time.Second): //lint:allow wallclock a wait on another process that no bubble holds
		t.Fatal("ward never asked motte for its subscriptions")
	}
	base := h.seedMain()
	h.branchFrom(base, "feature/x", "c.txt", "c\n")
	h.awaitLand(p, h.postLand(p, "main", "feature/x", nil).ID, "landed")
}

type lostLandSignal struct {
	workflow.Handle
	lost atomic.Bool
}

func (l *lostLandSignal) Signal(ctx context.Context, k workflow.Key) error {
	if strings.HasPrefix(string(k), "land:") && !l.lost.Swap(true) {
		return errors.New("the signal was lost")
	}
	return l.Handle.Signal(ctx, k)
}

func TestRepeatedLandIDSignalsAgainAfterALostSignal(t *testing.T) {
	traceInMemory()
	h := newLandHarness(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Drive: func(b workflow.Bound) workflow.Handle {
		return &lostLandSignal{Handle: local.Factory(b)}
	}})
	base := h.seedMain()
	h.branchFrom(base, "feature/x", "c.txt", "from the branch\n")
	body := h.landBody("feature/x", map[string]any{"id": "land-retry-1"})
	if code, out := p.Do("POST", "/v1/lands", h.landToken(h.Repo), body, nil); code != http.StatusInternalServerError {
		t.Fatalf("post with a lost signal = %d %s, want 500", code, out)
	}
	if code, out := p.Do("POST", "/v1/lands", h.landToken(h.Repo), body, nil); code != http.StatusAccepted {
		t.Fatalf("repeat of the post = %d %s, want 202", code, out)
	}
	h.awaitLand(p, "land-retry-1", "landed")
}
