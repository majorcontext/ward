package serve_test

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.majorcontext.com/ward/internal/mirror"
	statesqlite "go.majorcontext.com/ward/internal/state/sqlite"
	"go.majorcontext.com/ward/internal/wardtest"
)

// fillRemote gives the remote main with n commits, a branch and an annotated tag, and returns the tip of main.
// The committer time of the commits grows with their number, so the seed order of the refs is fixed.
func (h *harness) fillRemote(n, size int) string {
	h.T.Helper()
	files := map[string]string{}
	var tip string
	for i := range n {
		name := fmt.Sprintf("f%d.txt", i)
		files[name] = name
		if size > 0 {
			files[name] += strings.Repeat("0", size)
		}
		objs := wardtest.CommitObjs(files, tip, name, 1700000000+int64(i)*60)
		tip = objs[len(objs)-1].Id
		h.fillObjects(objs)
	}
	tag := wardtest.NewObj("tag", fmt.Appendf(nil, "object %s\ntype commit\ntag v1\ntagger a <a@example.com> 1700000000 +0000\n\nrelease\n", tip))
	files["x.txt"] = "x"
	objs := wardtest.CommitObjs(files, tip, "x", 1700000000+int64(n)*60)
	h.fillObjects(append(objs, tag))
	for ref, id := range map[string]string{"refs/heads/main": tip, "refs/heads/feature/x": objs[len(objs)-1].Id, "refs/tags/v1": tag.Id} {
		if err := wardtest.WriteRef(h.Remote.Dir, ref, id); err != nil {
			h.T.Fatal(err)
		}
	}
	return tip
}

func (h *harness) fillObjects(objs []wardtest.GitObj) {
	h.T.Helper()
	if err := wardtest.WriteLoose(h.Remote.Dir, objs); err != nil {
		h.T.Fatal(err)
	}
}

func (h *harness) motteRefs() map[string]string {
	h.T.Helper()
	refs, err := h.ReadClient().Refs(h.T.Context())
	if err != nil {
		h.T.Fatal(err)
	}
	out := map[string]string{}
	for _, r := range refs {
		out[r.Name] = r.Commit
	}
	return out
}

// wantPushGrants fails the test unless each push of ward to motte carried a grant that names one ref of want, and the
// pushes together named every ref of want.
func (h *harness) wantPushGrants(want ...string) {
	h.T.Helper()
	h.Mu.Lock()
	seen := slices.Clone(h.Grants)
	h.Mu.Unlock()
	named := map[string]bool{}
	for _, g := range seen {
		if !strings.HasSuffix(g.Path, "/git-receive-pack") {
			continue
		}
		refs := g.Claims(h.T).Refs
		if len(refs) != 1 || !slices.Contains(want, refs[0]) {
			h.T.Errorf("a push of ward carried a grant that names %q, want one of %q", refs, want)
		}
		named[strings.Join(refs, ",")] = true
	}
	for _, name := range want {
		if !named[name] {
			h.T.Errorf("no push of ward carried a grant that names %q", name)
		}
	}
}

var seedRefs = []string{"main", "feature/*", "refs/tags/*"}

func (h *harness) wantSeeded() {
	h.T.Helper()
	got := h.motteRefs()
	for name, git := range map[string]string{"main": "refs/heads/main", "feature/x": "refs/heads/feature/x", "refs/tags/v1": "refs/tags/v1"} {
		if got[name] == "" || got[name] != h.Remote.Tip(git) {
			h.T.Errorf("motte %s = %q, remote %s = %q", name, got[name], git, h.Remote.Tip(git))
		}
	}
}

func TestSeedCopiesTheRemoteOnceAndMirrorsBackAfterARestart(t *testing.T) {
	h := newHarness(t)
	h.Http = true
	h.fillRemote(2, 0)
	hold, release := h.Remote.Hold()
	p := h.StartWard(wardtest.Opts{Refs: seedRefs, Seed: true, NoWait: true, Proxied: true})
	<-hold
	if st := p.Status().State; st != "seeding" {
		t.Fatalf("state during the seed = %q, want seeding", st)
	}
	release()
	h.WaitFor("the seed", func() bool { return h.Count("seed") > 0 && h.Count("reconcile") > 0 })
	h.wantSeeded()
	h.wantPushGrants("main", "feature/x", "refs/tags/v1")
	h.WaitFor("a synced mirror", func() bool { return p.Status().State == "synced" })
	if got := p.Metric(`ward_mirror_seeds_total{mirror="m1",result="seeded"}`); got != 1 {
		t.Fatalf("seeded = %v, want 1", got)
	}

	p.Stop()
	h.Remote.SetRef("refs/heads/feature/late", h.Remote.Tip("refs/heads/main"))
	p = h.StartWard(wardtest.Opts{Refs: seedRefs, Seed: true})
	h.Skip()
	h.Git("fetch", "-q", "origin", "main")
	h.Git("checkout", "-q", "-B", "w", "FETCH_HEAD")
	c := h.GitCommit("new.txt", "n")
	h.Push("feature/y", c, false)
	h.Relay(p)
	h.waitTip("feature/y", c)
	if got := p.Metric(`ward_mirror_seeds_total{mirror="m1",result="seeded"}`); got != 0 {
		t.Fatalf("a restart seeded again: %v", got)
	}
	if _, ok := h.motteRefs()["feature/late"]; ok {
		t.Fatal("a restart copied a ref of the remote into motte")
	}
}

func TestSeedIsRefusedWhenTheMotteRepositoryHasHistory(t *testing.T) {
	h := newHarness(t)
	h.fillRemote(2, 0)
	h.Push("feature/a", h.Commit("a.txt", "1"), false)
	before := h.motteRefs()
	p := h.StartWard(wardtest.Opts{Refs: seedRefs, Seed: true, NoWait: true})
	h.WaitFor("a refused seed", func() bool { return p.Status().State == "seed_refused" })
	if got := p.Metric(`ward_mirror_seeds_total{mirror="m1",result="refused"}`); got != 1 {
		t.Fatalf("refused = %v, want 1", got)
	}
	if after := h.motteRefs(); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatalf("motte refs changed: %v -> %v", before, after)
	}
	if tip := h.Remote.Tip("refs/heads/feature/a"); tip != "" {
		t.Fatalf("a refused seed mirrored a ref to the remote: %s", tip)
	}
}

func TestSeedFetchesWithAnInstallationToken(t *testing.T) {
	h := newHarness(t)
	h.fillRemote(1, 0)
	clk := wardtest.NewFakeClock(func() { h.Note("timer", "") })
	gh := wardtest.NewFakeGitHub(t, h.Remote, clk)
	h.StartWard(wardtest.Opts{Refs: seedRefs, Seed: true, Clock: clk, App: gh})
	h.wantSeeded()
	if gh.Issued() == 0 {
		t.Fatal("the seed used no installation token")
	}
}

func TestSeedPushesALongRefInSeveralPushes(t *testing.T) {
	h := newHarness(t)
	h.fillRemote(6, 0)
	h.Skip()
	h.StartWard(wardtest.Opts{Refs: seedRefs, Seed: true, SeedObjects: "7"})
	h.wantSeeded()
	main := 0
	for _, ev := range h.Events() {
		if ev.Ref == "main" {
			main++
		}
	}
	if main != 3 {
		t.Fatalf("main moved %d times, want 3 pushes of 2 commits", main)
	}
}

// partialSeed starts a seed whose second push to motte fails, and returns when it waits to retry.
func (h *harness) partialSeed(clk *wardtest.FakeClock) *wardtest.Proc {
	h.T.Helper()
	h.Proxy()
	h.PushesLeft.Store(1)
	h.LimitPushes.Store(true)
	p := h.StartWard(wardtest.Opts{Refs: seedRefs, Seed: true, SeedObjects: "7", Proxied: true, Clock: clk, NoWait: true})
	h.WaitFor("a failed seed", func() bool { return clk.Pending() >= 1 })
	return p
}

func TestSeedResumeWritesNothingToTheRemoteBeforeItFinishes(t *testing.T) {
	h := newHarness(t)
	h.fillRemote(4, 0)
	h.Skip()
	h.Remote.LogPushes()
	p := h.partialSeed(wardtest.NewFakeClock(func() { h.Note("timer", "") }))
	h.Relay(p)
	p.Stop()
	h.LimitPushes.Store(false)
	p = h.StartWard(wardtest.Opts{Refs: seedRefs, Seed: true, SeedObjects: "7", Proxied: true})
	h.WaitFor("the seed", func() bool { return h.Count("seed") > 0 })
	h.WaitFor("a synced mirror", func() bool { return p.Status().State == "synced" })
	h.wantSeeded()
	if log := h.Remote.PushLog(); log != "" {
		t.Fatalf("the remote was written during the seed:\n%s", log)
	}
}

func TestSeedResumeNeverOverwritesARefThatMotteMovedMeanwhile(t *testing.T) {
	h := newHarness(t)
	h.fillRemote(4, 0)
	clk := wardtest.NewFakeClock(func() { h.Note("timer", "") })
	p := h.partialSeed(clk)
	caller := h.Commit("c.txt", "caller")
	h.Push("feature/x", caller, false)
	h.LimitPushes.Store(false)
	clk.Advance(10 * time.Minute)
	h.WaitFor("a refused seed", func() bool { return p.Status().State == "seed_refused" })
	if got := h.motteRefs()["feature/x"]; got != caller {
		t.Fatalf("feature/x = %s, want the commit of the caller %s", got, caller)
	}
}

func TestSeedBoundsTheInflatedSizeOfEachPush(t *testing.T) {
	h := newHarness(t)
	h.fillRemote(3, 1<<16)
	h.Skip()
	h.StartWard(wardtest.Opts{Refs: seedRefs, Seed: true, SeedInflated: fmt.Sprint(3 << 15)})
	h.wantSeeded()
	main := 0
	for _, ev := range h.Events() {
		if ev.Ref == "main" {
			main++
		}
	}
	if main != 3 {
		t.Fatalf("main moved %d times, want 3 pushes of one 64 KiB file", main)
	}
}

func TestSeedRecoversFromACorruptClone(t *testing.T) {
	h := newHarness(t)
	h.fillRemote(4, 0)
	h.Skip()
	clk := wardtest.NewFakeClock(func() { h.Note("timer", "") })
	h.partialSeed(clk)
	objects, _ := filepath.Glob(filepath.Join(h.DataDir, "clones", "*.git", "objects", "??", "*"))
	for _, o := range objects {
		_ = os.Chmod(o, 0o644)
		if err := os.WriteFile(o, []byte("corrupt"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	h.LimitPushes.Store(false)
	clk.Advance(10 * time.Minute)
	h.WaitFor("the seed", func() bool { return h.Count("seed") > 0 })
	h.wantSeeded()
}

func TestSeedAndMirrorIgnoreEveryRefThatIsNoBranchOrTag(t *testing.T) {
	h := newHarness(t)
	h.fillRemote(2, 0)
	pull := h.Remote.Tip("refs/heads/main")
	h.Remote.SetRef("refs/pull/1/head", pull)
	h.Remote.LogPushes()
	p := h.StartWard(wardtest.Opts{Refs: []string{"*"}, Seed: true})
	h.wantSeeded()
	h.WaitFor("a synced mirror", func() bool { return p.Status().State == "synced" })
	if _, ok := h.motteRefs()["refs/pull/1/head"]; ok {
		t.Fatal("the seed imported a pull ref")
	}
	if log := h.Remote.PushLog(); log != "" {
		t.Fatalf("ward wrote to the remote:\n%s", log)
	}
}

func TestStartDeletesOnlyTheNonMirrorableRefsThatAnEarlierSeedWrote(t *testing.T) {
	h := newHarness(t)
	h.Skip()
	c := h.GitCommit("a.txt", "1")
	h.Git("push", "-q", "origin", c+":refs/pull/1/head", c+":refs/pull/2/head")
	store, err := statesqlite.Open(t.Context(), filepath.Join(h.DataDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, step := range []error{
		store.SetSeed(t.Context(), wardtest.MirrorName, "done"),
		store.SetSeedRef(t.Context(), wardtest.MirrorName, "refs/pull/1/head", mirror.SeedRef{Commit: c}),
		store.Reconciled(t.Context(), wardtest.MirrorName, map[string]string{"refs/pull/1/head": ""}, now, 0, 0),
		store.RecordFailure(t.Context(), wardtest.MirrorName, "refs/pull/1/head", 1, mirror.ClassRemoteRejected, "rejected", now, now),
		store.Close(),
	} {
		if step != nil {
			t.Fatal(step)
		}
	}
	p := h.StartWard(wardtest.Opts{Refs: []string{"*"}, NoWait: true, Proxied: true})
	h.WaitFor("the cleanup", func() bool { return h.Count("cleanup") > 0 })
	h.wantPushGrants("refs/pull/1/head")
	refs := h.motteRefs()
	if _, ok := refs["refs/pull/1/head"]; ok {
		t.Fatal("the pull ref of the seed is still in motte")
	}
	if refs["refs/pull/2/head"] != c {
		t.Fatalf("a ref that the seed did not write changed: %q", refs["refs/pull/2/head"])
	}
	if _, ok := p.Status().Ref("refs/pull/1/head"); ok {
		t.Fatal("the state still holds the pull ref")
	}
	if n := p.Metric(`ward_mirror_failing_refs{class="remote_rejected",mirror="m1"}`); n != 0 {
		t.Fatalf("failing refs = %v, want 0", n)
	}
}

func TestPruneUnknownNeverDeletesARemotePullRef(t *testing.T) {
	h := newHarness(t)
	h.fillRemote(1, 0)
	pull := h.Remote.Tip("refs/heads/main")
	h.Remote.SetRef("refs/pull/1/head", pull)
	h.StartWard(wardtest.Opts{Refs: []string{"*"}, Prune: true})
	h.WaitFor("the branch pruned", func() bool { return h.Remote.Tip("refs/heads/feature/x") == "" })
	if got := h.Remote.Tip("refs/pull/1/head"); got != pull {
		t.Fatalf("remote pull ref = %q, want %q", got, pull)
	}
}
