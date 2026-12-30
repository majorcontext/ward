package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.majorcontext.com/motte/client"

	"go.majorcontext.com/ward/internal/runner"
	"go.majorcontext.com/ward/internal/wardtest"
	"go.majorcontext.com/ward/runnerdiff"
	"go.majorcontext.com/ward/wardapi"
)

const threeProjects = `{"checks":[
	{"name":"lib-test","inputs":["lib/l.txt"],"run":["sh","-c","test ! -e app && grep good lib/l.txt"]},
	{"name":"app-test","inputs":["app","lib"],"run":["sh","-c","test ! -e site && cat app/a.txt lib/l.txt"]},
	{"name":"site-test","inputs":["site"],"run":["sh","-c","test ! -e .ward && cat site/s.txt"]},
]}`

func (r *fakeRunner) prove(p *wardProc, n int) []string {
	r.t.Helper()
	var names []string
	for range n {
		req := r.next()
		if r.h.treeOf(req.Commit) != req.Tree || r.h.treeOf(req.Base) != req.BaseTree {
			r.t.Fatalf("request %+v: a commit has another tree", req)
		}
		dir := r.t.TempDir()
		grant := func(context.Context) (string, error) { return r.h.Motte.ReadGrant(r.t, r.h.Repo), nil }
		if err := (runner.MotteFetcher{URL: r.h.Motte.URL}).Fetch(r.t.Context(), req, grant, dir); err != nil {
			r.t.Fatal(err)
		}
		cmd := exec.Command(req.Check.Run[0], req.Check.Run[1:]...)
		cmd.Dir = dir
		status := "pass"
		out, err := cmd.CombinedOutput()
		if err != nil {
			status = "fail"
		}
		p.answer(req, status, string(out))
		names = append(names, req.Check.Name)
	}
	slices.Sort(names)
	return names
}

func (h *harness) projects(file string) string {
	h.T.Helper()
	base := h.CommitOn(h.mainTip(), map[string]string{"lib/l.txt": "good\n", "app/a.txt": "a\n", "site/s.txt": "s\n", ".ward/checks.json": file}, "seed")
	h.Push("main", base, false)
	h.protectMain()
	return base
}

func TestProjectsThatShareARepositoryRunOnlyTheChecksThatALandCanAffect(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	base := h.projects(threeProjects)
	h.branchFrom(base, "feature/prime", "site/s.txt", "s1\n")
	prime := h.postLand(p, "main", "feature/prime", map[string]any{"base": base})
	if got := run.prove(p, 3); !slices.Equal(got, []string{"app-test", "lib-test", "site-test"}) {
		t.Fatalf("the first land ran %v", got)
	}
	h.awaitLand(p, prime.ID, "landed")
	h.Hist.Files[h.mainTip()] = h.With(base, "site/s.txt", "s1\n")
	for _, c := range []struct {
		file, content string
		want          []string
	}{
		{"lib/l.txt", "good 2\n", []string{"app-test", "lib-test"}},
		{"app/a.txt", "a2\n", []string{"app-test"}},
		{"site/s.txt", "s2\n", []string{"site-test"}},
	} {
		tip := h.mainTip()
		branch := "feature/" + strings.ReplaceAll(c.file, "/", "-")
		files := h.branchFiles(tip, branch, map[string]string{c.file: c.content})
		l := h.postLand(p, "main", branch, map[string]any{"base": tip})
		got := run.prove(p, len(c.want))
		for _, ck := range h.awaitLand(p, l.ID, "landed").Checks {
			if !ck.View || ck.Tree == "" || ck.RequestID == "" || ck.Reused == slices.Contains(c.want, ck.Name) {
				t.Errorf("a change of %s shows %+v, want a view that is reused unless it ran", c.file, ck)
			}
		}
		h.Hist.Files[h.mainTip()] = files
		if more := run.extra(); len(more) != 0 {
			t.Errorf("a change of %s also asked for %+v", c.file, more)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("a change of %s ran %v, want %v", c.file, got, c.want)
		}
	}
	if more := run.extra(); len(more) != 0 {
		t.Errorf("the lands also asked for %+v", more)
	}
	tip := h.mainTip()
	h.branchFrom(tip, "feature/readme", "README", "r\n")
	if l := h.awaitLand(p, h.postLand(p, "main", "feature/readme", map[string]any{"base": tip}).ID, "failed"); l.Error.Code != "land_invalid" || l.Error.Details["path"] != "README" {
		t.Errorf("a change of a file that no check reads = %+v", l.Error)
	}
	h.provesWhatAChangeAddsAndNarrows(p, run)
	h.coversEachDirectoryAndDeletesOneInTwoLands(p, run)
}

// readsTheCheckFile gives lib-test the directory of the check file as an input, so a change of the file is in a view.
func readsTheCheckFile(file string) string {
	return strings.Replace(file, `"inputs":["lib/l.txt"]`, `"inputs":["lib/l.txt",".ward"]`, 1)
}

func (h *harness) provesWhatAChangeAddsAndNarrows(p *wardProc, run *fakeRunner) {
	h.T.Helper()
	tip := h.mainTip()
	for name, c := range map[string]struct{ file, want string }{
		"drops-a-needed-input": {strings.TrimSuffix(strings.Replace(threeProjects, `"app","lib"`, `"app"`, 1), "}") + `,"unchecked":["lib"]}`, "app-test"},
		"adds-a-failing-check": {strings.TrimSuffix(threeProjects, "]}") + `{"name":"blind","inputs":["app"],"run":["cat","app/a.txt","lib/l.txt"]}]}`, "blind"},
	} {
		h.branchFrom(tip, "feature/"+name, ".ward/checks.json", readsTheCheckFile(c.file))
		l := h.postLand(p, "main", "feature/"+name, map[string]any{"base": tip})
		run.prove(p, 2)
		if got := h.awaitLand(p, l.ID, "failed"); got.Error.Code != "check_failed" || got.Error.Details["check"] != c.want ||
			!slices.ContainsFunc(got.Checks, func(ck wardapi.LandCheck) bool { return ck.State == "fail" && ck.Tree == got.Error.Details["tree"] }) {
			h.T.Errorf("%s: %+v, want a failure of %s on the tree of its check", name, got, c.want)
		}
	}
}

func (h *harness) coversEachDirectoryAndDeletesOneInTwoLands(p *wardProc, run *fakeRunner) {
	h.T.Helper()
	tip := h.mainTip()
	h.branchFrom(tip, "feature/new", "docs/d.txt", "d\n")
	if l := h.awaitLand(p, h.postLand(p, "main", "feature/new", map[string]any{"base": tip}).ID, "failed"); l.Error.Code != "land_invalid" || !strings.Contains(l.Error.Message, `directory "docs"`) {
		h.T.Fatalf("land = %+v", l.Error)
	}
	head, _, _ := strings.Cut(readsTheCheckFile(threeProjects), `	{"name":"site-test"`)
	files := h.branchFiles(tip, "feature/move", map[string]string{".ward/checks.json": head + `],"unchecked":["site"]}`})
	move := h.postLand(p, "main", "feature/move", map[string]any{"base": tip})
	run.prove(p, 1)
	h.awaitLand(p, move.ID, "landed")
	delete(files, "site/s.txt")
	files[".ward/checks.json"] = head + "]}"
	tip = h.mainTip()
	h.Push("feature/delete", h.CommitOn(tip, files, "delete"), false)
	gone := h.postLand(p, "main", "feature/delete", map[string]any{"base": tip})
	run.prove(p, 1)
	h.awaitLand(p, gone.ID, "landed")
	if more := run.extra(); len(more) != 0 || !h.mainLacks("site/s.txt") {
		h.T.Fatalf("the two lands ran %+v", more)
	}
}

func (h *harness) branchFiles(base, branch string, edits map[string]string) map[string]string {
	h.T.Helper()
	files := maps.Clone(h.Hist.Files[base])
	maps.Copy(files, edits)
	h.Push(branch, h.CommitOn(base, files, "edit"), false)
	return files
}

func TestALandKeepsItsPassWhenTheLandBeforeItInTheTrainFailsInAnotherProject(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	tip := h.projects(threeProjects)
	h.branchFrom(tip, "feature/block", "site/1", "1\n")
	h.branchFrom(tip, "feature/bad", "lib/l.txt", "broken\n")
	h.branchFrom(tip, "feature/good", "site/2", "2\n")
	block := h.postLand(p, "main", "feature/block", nil)
	req := run.next()
	h.Push("feature/odd", h.commitOdd(tip, h.Hist.Files[tip], "100644 l.txt", "100664 l.txt"), false)
	bad, good := h.postLand(p, "main", "feature/bad", nil), h.postLand(p, "main", "feature/good", nil)
	odd := h.postLand(p, "main", "feature/odd", nil)
	p.answer(req, "pass", "ok")
	run.prove(p, 2)
	h.awaitLand(p, block.ID, "landed")
	if got := run.prove(p, 3); !slices.Equal(got, []string{"app-test", "lib-test", "site-test"}) {
		t.Fatalf("the train ran %v", got)
	}
	if l := h.awaitLand(p, bad.ID, "failed"); l.Error.Details["check"] != "lib-test" {
		t.Fatalf("bad = %+v", l.Error)
	}
	h.awaitLand(p, good.ID, "landed")
	if l := h.awaitLand(p, odd.ID, "failed"); l.Error.Code != "land_invalid" || !strings.Contains(l.Error.Message, "not canonical") {
		t.Fatalf("odd = %+v", l.Error)
	}
	if more := run.extra(); len(more) != 0 || h.mainFile("site/2") != "2" {
		t.Fatalf("the land after the failed one ran again: %+v", more)
	}
}

func TestATrainRunsNoEgressCommandOfALandThatHasNotLanded(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run, Egress: []string{"net"}})
	base := h.seedChecked(unitChecks)
	h.branchFrom(base, "feature/block", "b.txt", "b\n")
	h.branchFrom(base, "feature/net", ".ward/checks.json", strings.TrimSuffix(unitChecks, "]}")+`,{"name":"net","egress":true,"run":["true"]}]}`)
	h.branchFrom(base, "feature/next", "c.txt", "c\n")
	block := h.postLand(p, "main", "feature/block", nil)
	req := run.next()
	brings, next := h.postLand(p, "main", "feature/net", nil), h.postLand(p, "main", "feature/next", nil)
	p.answer(req, "pass", "ok")
	h.awaitLand(p, block.ID, "landed")
	for _, r := range append([]runnerRequest{run.next()}, run.extra()...) {
		if r.Check.Egress {
			t.Errorf("%s got egress before the land that brings it landed", r.Check.Name)
		}
		p.answer(r, "pass", "ok")
	}
	h.awaitLand(p, brings.ID, "landed")
	reqs := []runnerRequest{run.next(), run.next()}
	if reqs[0].Check.Egress {
		reqs[0], reqs[1] = reqs[1], reqs[0]
	}
	if reqs[0].Check.Egress == reqs[1].Check.Egress || reqs[0].Check.Name != "unit" || reqs[1].Check.Name != "net" {
		t.Errorf("the land after it asked for %+v, want unit and net", reqs)
	}
	for _, r := range reqs {
		p.answer(r, "pass", "ok")
	}
	h.awaitLand(p, next.ID, "landed")
}

func (h *harness) commitOdd(parent string, files map[string]string, old, odd string) string {
	h.T.Helper()
	objs, root := wardtest.TreeObjs(files)
	i := slices.IndexFunc(objs, func(o wardtest.GitObj) bool { return o.Kind == "tree" && bytes.Contains(o.Data, []byte(old)) })
	tree := wardtest.NewObj("tree", bytes.Replace(objs[i].Data, []byte(old), []byte(odd), 1))
	from, _ := hex.DecodeString(objs[i].Id)
	to, _ := hex.DecodeString(tree.Id)
	root = wardtest.NewObj("tree", bytes.Replace(root.Data, from, to, 1))
	who := "a <a@example.com> 1700000000 +0000"
	c := wardtest.NewObj("commit", fmt.Appendf(nil, "tree %s\nparent %s\nauthor %s\ncommitter %s\n\nodd\n", root.Id, parent, who, who))
	var put []client.Object
	for _, o := range append(objs, tree, root, c) {
		put = append(put, client.Object{Type: o.Kind, Data: o.Data})
	}
	if _, err := h.Hist.Node.PutObjects(h.T.Context(), put); err != nil {
		h.T.Fatal(err)
	}
	h.Hist.Files[c.Id] = files
	return c.Id
}

func TestALandWithViewsResumesAfterARestartListsItsRunsAndKeysADiffByTheView(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	tip := h.projects(`{"checks":[{"name":"site-test","key":"diff","inputs":["site"],"run":["true"]}],"unchecked":["app","lib"]}`)
	h.branchFiles(tip, "feature/x", map[string]string{"site/s.txt": "s2\n", "app/a.txt": "a3\n"})
	l := h.postLand(p, "main", "feature/x", nil)
	req := run.next()
	grant := func(context.Context) (string, error) { return h.Motte.ReadGrant(t, h.Repo), nil }
	diff, err := (runner.MotteFetcher{URL: h.Motte.URL}).Diff(t.Context(), req, grant, runnerdiff.Default)
	if err != nil || !strings.Contains(string(diff), "site/s.txt") || strings.Contains(string(diff), "app/a.txt") {
		t.Fatalf("diff of the view = %q, %v", diff, err)
	}
	h.awaitLand(p, l.ID, "checking")
	p.Stop()
	p = h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	p.answer(req, "pass", "ok")
	h.awaitLand(p, l.ID, "landed")
	_, page := p.list(h.landToken(h.Repo), "/v1/lands/"+l.ID+"/checks")
	if !slices.Contains(fields(page.Items, "request_id"), req.RequestID) || len(run.extra()) != 0 {
		t.Fatalf("runs of the land = %+v, want %s in them", page.Items, req.RequestID)
	}
}

func TestALandWithInputsSaysWhenTheKeyOfWardCannotStoreAView(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	target, _ := url.Parse(h.Motte.URL)
	rp := httputil.NewSingleHostReverseProxy(target)
	motte := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/vcs/packs/") {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"no","details":{}}}`))
			return
		}
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(motte.Close)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run, Env: map[string]string{"WARD_MOTTE_URL": motte.URL}})
	base := h.seedChecked(readsTheCheckFile(threeProjects))
	h.branchFrom(base, "feature/x", "lib/l.txt", "good\n")
	refused := func(l landState) {
		t.Helper()
		if l = h.awaitLand(p, l.ID, "failed"); l.Error.Code != "land_invalid" || !strings.Contains(l.Error.Message, "scope import") {
			t.Fatalf("land = %+v", l.Error)
		}
	}
	refused(h.postLand(p, "main", "feature/x", nil))
	h.branchFrom(base, "feature/rename", ".ward/checks.json", unitChecks)
	refused(h.postLand(p, "main", "feature/rename", nil))

	files := h.branchFiles(base, "feature/whole", map[string]string{".ward/checks.json": regexp.MustCompile(`"inputs":\[[^]]*\],`).ReplaceAllString(threeProjects, "")})
	pass := func(l landState) {
		t.Helper()
		reqs := []runnerRequest{run.next(), run.next(), run.next()}
		for _, req := range reqs {
			p.answer(req, "pass", "ok")
		}
		h.awaitLand(p, l.ID, "landed")
		if whole := h.treeOf(h.mainTip()); slices.ContainsFunc(reqs, func(r runnerRequest) bool { return r.Tree != whole }) {
			t.Errorf("requests %+v, want the whole tree %s", reqs, whole)
		}
	}
	pass(h.postLand(p, "main", "feature/whole", nil))

	tip := h.mainTip()
	h.Hist.Files[tip] = files
	h.branchFrom(tip, "feature/block", "b.txt", "b\n")
	h.branchFrom(tip, "feature/plain", "c.txt", "c\n")
	h.branchFrom(tip, "feature/adds", ".ward/checks.json", threeProjects)
	block := h.postLand(p, "main", "feature/block", nil)
	h.awaitLand(p, block.ID, "checking")
	plain, adds := h.postLand(p, "main", "feature/plain", nil), h.postLand(p, "main", "feature/adds", nil)
	pass(block)
	pass(plain)
	refused(adds)
}
