package main

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"go.majorcontext.com/ward/internal/runner"
	"go.majorcontext.com/ward/runnerdiff"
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
		grant := func(context.Context) (string, error) { return r.h.motte.ReadGrant(r.t, r.h.repo), nil }
		if err := (runner.MotteFetcher{URL: r.h.motte.URL}).Fetch(r.t.Context(), req, grant, dir); err != nil {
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

func (h *harness) seedProjects(p *wardProc, run *fakeRunner, file string) string {
	h.t.Helper()
	base := h.commitOn(h.mainTip(), map[string]string{"lib/l.txt": "good\n", "app/a.txt": "a\n", "site/s.txt": "s\n", ".ward/checks.json": file}, "seed")
	h.push("main", base, false)
	h.protectMain()
	h.branchFrom(base, "feature/prime", "README", "r\n")
	l := h.postLand(p, "main", "feature/prime", nil)
	if got := run.prove(p, 3); !slices.Equal(got, []string{"app-test", "lib-test", "site-test"}) {
		h.t.Fatalf("the first land ran %v", got)
	}
	h.awaitLand(p, l.ID, "landed")
	tip := h.mainTip()
	h.hist.files[tip] = h.with(base, "README", "r\n")
	return tip
}

func TestALandRunsOnlyTheChecksWhoseInputsItChanges(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardOpts{noMirror: true, runner: run})
	h.seedProjects(p, run, threeProjects)
	for _, c := range []struct {
		file, content string
		want          []string
	}{
		{"lib/l.txt", "good 2\n", []string{"app-test", "lib-test"}},
		{"app/a.txt", "a2\n", []string{"app-test"}},
		{"site/s.txt", "s2\n", []string{"site-test"}},
		{"README", "r2\n", nil},
	} {
		tip := h.mainTip()
		branch := "feature/" + strings.ReplaceAll(c.file, "/", "-")
		files := h.branchFiles(tip, branch, map[string]string{c.file: c.content})
		l := h.postLand(p, "main", branch, nil)
		got := run.prove(p, len(c.want))
		h.awaitLand(p, l.ID, "landed")
		h.hist.files[h.mainTip()] = files
		if more := run.extra(); !slices.Equal(got, c.want) || len(more) != 0 {
			t.Errorf("a change of %s ran %v and %d more, want %v", c.file, got, len(more), c.want)
		}
	}
}

func (h *harness) branchFiles(base, branch string, edits map[string]string) map[string]string {
	h.t.Helper()
	files := maps.Clone(h.hist.files[base])
	maps.Copy(files, edits)
	h.push(branch, h.commitOn(base, files, "edit"), false)
	return files
}

func TestALandKeepsItsPassWhenTheLandBeforeItInTheTrainFailsInAnotherProject(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardOpts{noMirror: true, runner: run})
	tip := h.seedProjects(p, run, threeProjects)
	h.branchFrom(tip, "feature/block", "site/1", "1\n")
	h.branchFrom(tip, "feature/bad", "lib/l.txt", "broken\n")
	h.branchFrom(tip, "feature/good", "site/2", "2\n")
	block := h.postLand(p, "main", "feature/block", nil)
	req := run.next()
	bad, good := h.postLand(p, "main", "feature/bad", nil), h.postLand(p, "main", "feature/good", nil)
	p.answer(req, "pass", "ok")
	h.awaitLand(p, block.ID, "landed")
	if got := run.prove(p, 3); !slices.Equal(got, []string{"app-test", "lib-test", "site-test"}) {
		t.Fatalf("the train ran %v", got)
	}
	if l := h.awaitLand(p, bad.ID, "failed"); l.Error.Details["check"] != "lib-test" {
		t.Fatalf("bad = %+v", l.Error)
	}
	h.awaitLand(p, good.ID, "landed")
	if more := run.extra(); len(more) != 0 || h.mainFile("site/2") != "2" {
		t.Fatalf("the land after the failed one ran again: %+v", more)
	}
}

func TestATrainRunsNoEgressCommandOfALandThatHasNotLanded(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardOpts{noMirror: true, runner: run, egress: []string{"net"}})
	tip := h.seedProjects(p, run, threeProjects)
	h.branchFrom(tip, "feature/block", "site/1", "1\n")
	net := strings.TrimSuffix(threeProjects, "]}") + `{"name":"net","inputs":["site"],"egress":true,"run":["true"]}]}`
	h.branchFiles(tip, "feature/net", map[string]string{".ward/checks.json": net, "lib/l.txt": "good 2\n"})
	h.branchFrom(tip, "feature/next", "site/2", "2\n")
	block := h.postLand(p, "main", "feature/block", nil)
	req := run.next()
	brings, next := h.postLand(p, "main", "feature/net", nil), h.postLand(p, "main", "feature/next", nil)
	p.answer(req, "pass", "ok")
	h.awaitLand(p, block.ID, "landed")
	reqs := append([]runnerRequest{run.next(), run.next()}, run.extra()...)
	for _, r := range reqs {
		if r.Check.Egress {
			t.Errorf("%s got egress before the land that brings it landed", r.Check.Name)
		}
		p.answer(r, "pass", "ok")
	}
	h.awaitLand(p, brings.ID, "landed")
	if got := run.prove(p, 2); !slices.Equal(got, []string{"net", "site-test"}) {
		t.Errorf("the land after it ran %v", got)
	}
	h.awaitLand(p, next.ID, "landed")
}

func TestAChangeProvesTheChecksAndInputsThatItAddsAndTheInputsThatItNarrows(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardOpts{noMirror: true, runner: run})
	tip := h.seedProjects(p, run, threeProjects)
	for name, c := range map[string]struct{ file, want string }{
		"drops-a-needed-input": {strings.Replace(threeProjects, `"app","lib"`, `"app"`, 1), "app-test"},
		"adds-a-failing-check": {strings.TrimSuffix(threeProjects, "]}") + `{"name":"blind","inputs":["app"],"run":["cat","app/a.txt","lib/l.txt"]}]}`, "blind"},
	} {
		h.branchFrom(tip, "feature/"+name, ".ward/checks.json", c.file)
		l := h.postLand(p, "main", "feature/"+name, nil)
		run.prove(p, 1)
		if got := h.awaitLand(p, l.ID, "failed"); got.Error.Code != "check_failed" || got.Error.Details["check"] != c.want {
			t.Errorf("%s: %+v, want a failure of %s", name, got.Error, c.want)
		}
	}
}

func TestALandWithViewsResumesAfterARestartListsItsRunsAndKeysADiffByTheView(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardOpts{noMirror: true, runner: run})
	tip := h.seedProjects(p, run, strings.Replace(threeProjects, `"inputs":["site"]`, `"key":"diff","inputs":["site"]`, 1))
	h.branchFiles(tip, "feature/x", map[string]string{"site/s.txt": "s2\n", "README": "r3\n"})
	l := h.postLand(p, "main", "feature/x", nil)
	req := run.next()
	grant := func(context.Context) (string, error) { return h.motte.ReadGrant(t, h.repo), nil }
	diff, err := (runner.MotteFetcher{URL: h.motte.URL}).Diff(t.Context(), req, grant, runnerdiff.Default)
	if err != nil || !strings.Contains(string(diff), "site/s.txt") || strings.Contains(string(diff), "README") {
		t.Fatalf("diff of the view = %q, %v", diff, err)
	}
	h.awaitLand(p, l.ID, "checking")
	p.stop()
	p = h.startWard(wardOpts{noMirror: true, runner: run})
	p.answer(req, "pass", "ok")
	h.awaitLand(p, l.ID, "landed")
	_, page := p.list(h.landToken(h.repo), "/v1/lands/"+l.ID+"/checks")
	if !slices.Contains(fields(page.Items, "request_id"), req.RequestID) || len(run.extra()) != 0 {
		t.Fatalf("runs of the land = %+v, want %s in them", page.Items, req.RequestID)
	}
}

func TestALandWithInputsSaysWhenTheKeyOfWardCannotStoreAView(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	target, _ := url.Parse(h.motte.URL)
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
	p := h.startWard(wardOpts{noMirror: true, runner: run, env: map[string]string{"WARD_MOTTE_URL": motte.URL}})
	base := h.seedChecked(threeProjects)
	h.branchFrom(base, "feature/x", "lib/l.txt", "good\n")
	if l := h.awaitLand(p, h.postLand(p, "main", "feature/x", nil).ID, "failed"); l.Error.Code != "land_invalid" || !strings.Contains(l.Error.Message, "scope import") {
		t.Fatalf("land = %+v", l.Error)
	}
}
