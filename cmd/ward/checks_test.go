package main

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.majorcontext.com/motte/client"
	_ "modernc.org/sqlite"

	"go.majorcontext.com/ward/internal/check"
	"go.majorcontext.com/ward/internal/mottediff"
	statesqlite "go.majorcontext.com/ward/internal/state/sqlite"
	"go.majorcontext.com/ward/internal/token"
	"go.majorcontext.com/ward/internal/wardtest"
	"go.majorcontext.com/ward/runnerdiff"
	"go.majorcontext.com/ward/runnerdiff/runnerdifftest"
	"go.majorcontext.com/ward/runnerproto"
	"go.majorcontext.com/ward/wardapi"
)

func TestLandWaitsForAPassAndThenLandsTheCheckedTree(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	base := h.seedChecked(unitChecks)
	h.branchFrom(base, "feature/x", "c.txt", "c\n")
	l := h.awaitLand(p, h.postLand(p, "main", "feature/x", nil).ID, "checking")

	req := run.next()
	if req.Repo != h.Repo || req.Check.Name != "unit" || req.Check.TimeoutSeconds != 60 || req.Env != wardtest.RunnerEnv ||
		req.Tree != l.Tree || h.treeOf(req.Commit) != req.Tree || len(req.CheckHash) != 64 || strings.Join(req.Check.Run, " ") != "make test" {
		t.Fatalf("request = %+v, land = %+v", req, l)
	}
	if len(l.Checks) != 1 || l.Checks[0].Name != "unit" || l.Checks[0].State != "pending" {
		t.Fatalf("checks while waiting = %+v", l.Checks)
	}
	if h.mainTip() != base {
		t.Fatal("main moved before the check passed")
	}

	p.answer(req, "pass", "ok")
	done := h.awaitLand(p, l.ID, "landed")
	if h.treeOf(h.mainTip()) != req.Tree || done.Tip != h.mainTip() || done.Tree != req.Tree || done.Checks[0] != (wardapi.LandCheck{Name: "unit", State: "pass", Tree: req.Tree, RequestID: req.RequestID}) {
		t.Fatalf("landed = %+v, main tree %s, checked tree %s", done, h.treeOf(h.mainTip()), req.Tree)
	}
}

func TestLandEndsOnAFailAndMovesNothing(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	base := h.seedChecked(unitChecks)
	h.branchFrom(base, "feature/x", "c.txt", "c\n")
	l := h.postLand(p, "main", "feature/x", nil)
	req := run.next()
	p.answer(req, "fail", "2 tests failed")
	failed := h.awaitLand(p, l.ID, "failed")
	d := failed.Error.Details
	if failed.Error.Code != "check_failed" || d["check"] != "unit" || d["tree"] != req.Tree || d["summary"] != "2 tests failed" || d["log_url"] != "https://logs.example/"+req.RequestID || failed.Checks[0].State != "fail" {
		t.Fatalf("land = %+v", failed)
	}
	if h.mainTip() != base {
		t.Fatal("a failed check moved main")
	}
	if _, err := h.ReadClient().Ref(t.Context(), "refs/ward/candidates/"+l.ID); !errors.Is(err, client.ErrNotFound) {
		t.Fatalf("candidate ref after a failed check: %v", err)
	}
}

// sameTreeBranches makes two branches of base with one tree, and a ref other at base, so that one tree is landable twice.
func (h *harness) sameTreeBranches(base string) {
	h.T.Helper()
	h.branchFrom(base, "feature/a", "c.txt", "c\n")
	h.branchFrom(base, "feature/b", "c.txt", "c\n")
	h.Push("other", base, false)
}

func TestLandReusesAPassForALaterLandOfTheSameTree(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	base := h.seedChecked(unitChecks)
	h.sameTreeBranches(base)
	first := h.postLand(p, "main", "feature/a", nil)
	p.answer(run.next(), "pass", "ok")
	h.awaitLand(p, first.ID, "landed")

	second := h.awaitLand(p, h.postLand(p, "other", "feature/b", nil).ID, "landed")
	if second.Checks[0].State != "pass" || len(run.extra()) != 0 {
		t.Fatalf("second land = %+v, %d new requests", second, len(run.extra()))
	}
}

func TestLandAsksAgainAfterAFailAndShowsTheCheckAsFlaky(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	base := h.seedChecked(unitChecks)
	h.sameTreeBranches(base)
	first := h.postLand(p, "main", "feature/a", nil)
	p.answer(run.next(), "fail", "flake")
	h.awaitLand(p, first.ID, "failed")

	second := h.postLand(p, "other", "feature/b", nil)
	req := run.next()
	p.answer(req, "pass", "ok")
	done := h.awaitLand(p, second.ID, "landed")
	if done.Checks[0].State != "flaky" {
		t.Fatalf("checks = %+v, want flaky", done.Checks)
	}
}

func TestLandChecksTheNewCandidateWhenAnotherWriterMovesTheRefDuringTheChecks(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	base := h.seedChecked(unitChecks)
	h.branchFrom(base, "feature/x", "c.txt", "c\n")
	moved := h.branchFrom(base, "feature/m", "b.txt", "b\n")
	l := h.postLand(p, "main", "feature/x", nil)
	first := run.next()
	h.awaitLand(p, l.ID, "checking")
	cur, err := h.ReadClient().Ref(t.Context(), "main")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.MergeClient().SwapRef(t.Context(), "main", cur.Generation, moved); err != nil {
		t.Fatal(err)
	}

	p.answer(first, "pass", "ok")
	second := run.next()
	if second.Tree == first.Tree || second.RequestID == first.RequestID {
		t.Fatalf("the land asked about %+v again after the ref moved: first %+v", second, first)
	}
	if h.treeOf(h.mainTip()) == first.Tree {
		t.Fatal("the land moved the ref to a tree that the moved ref did not produce")
	}
	p.answer(second, "pass", "ok")
	done := h.awaitLand(p, l.ID, "landed")
	if h.treeOf(h.mainTip()) != second.Tree || done.Tree != second.Tree || h.mainFile("b.txt") != "b" || h.mainFile("c.txt") != "c" {
		t.Fatalf("land = %+v, main tree %s, checked tree %s", done, h.treeOf(h.mainTip()), second.Tree)
	}
}

func TestLandLandsTheTrialledHeadWhenItsBranchMovesDuringTheChecks(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	base := h.seedChecked(unitChecks)
	h.branchFrom(base, "feature/x", "c.txt", "c\n")
	l := h.postLand(p, "main", "feature/x", nil)
	req := run.next()
	h.awaitLand(p, l.ID, "checking")
	h.Push("feature/x", h.CommitOn(base, h.With(base, "d.txt", "d\n"), "edit d.txt"), true)

	p.answer(req, "pass", "ok")
	done := h.awaitLand(p, l.ID, "landed")
	if done.Tree != req.Tree || h.treeOf(h.mainTip()) != req.Tree || h.mainFile("c.txt") != "c" || len(run.extra()) != 0 {
		t.Fatalf("land = %+v, main tree %s, checked tree %s, extra requests %v: the land must land the head that the checks judged", done, h.treeOf(h.mainTip()), req.Tree, run.extra())
	}
}

func TestLandChangesNothingWhenTheWriteThatEndsOneLandAndRequeuesTheNextFails(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	logged := make(chan struct{}, 1)
	hook := func(line string) {
		if strings.Contains(line, "record the land") {
			select {
			case logged <- struct{}{}:
			default:
			}
		}
	}
	h.LogHook.Store(&hook)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	base := h.seedChecked(unitChecks)
	first, req, queued := h.queueBehindACheck(p, run, base, "b", "c")
	p.answer(req, "pass", "ok")
	h.awaitLand(p, first.ID, "landed")
	reqs := []runnerRequest{run.next(), run.next()}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(h.DataDir, "state.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(t.Context(), `CREATE TRIGGER failrequeue BEFORE UPDATE ON lands
		WHEN NEW.body LIKE '%"state":"queued"%' BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	p.answer(reqs[0], "fail", "b breaks it")
	<-logged
	tok := h.landToken(h.Repo)
	_, b := p.landGet(tok, queued[0].ID, "")
	_, c := p.landGet(tok, queued[1].ID, "")
	if b.State != "checking" || c.State != "checking" {
		t.Fatalf("b = %q, c = %q after a failed write: the failure of b and the requeue of c are one transaction, so neither may show", b.State, c.State)
	}
	if _, err := db.ExecContext(t.Context(), `DROP TRIGGER failrequeue`); err != nil {
		t.Fatal(err)
	}
	p.answer(reqs[1], "pass", "ok")

	alone := run.next()
	p.answer(alone, "pass", "ok")
	h.awaitLand(p, queued[0].ID, "failed")
	landed := h.awaitLand(p, queued[1].ID, "landed")
	if lacksB, c := h.mainLacks("b.txt"), h.mainFile("c.txt"); !lacksB || c != "c" || landed.Tree != alone.Tree || alone.Tree == reqs[1].Tree {
		t.Fatalf("main lacks b.txt = %t and holds c.txt %q, c = %+v: the land after a failed land must be judged again without it", lacksB, c, landed)
	}
}

func TestLandSendsOneRequestForOneTreeWhenTwoLandsWait(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	base := h.seedChecked(unitChecks)
	h.sameTreeBranches(base)
	a, b := h.postLand(p, "main", "feature/a", nil), h.postLand(p, "other", "feature/b", nil)
	h.awaitLand(p, a.ID, "checking")
	h.awaitLand(p, b.ID, "checking")
	p.answer(run.next(), "pass", "ok")
	h.awaitLand(p, a.ID, "landed")
	h.awaitLand(p, b.ID, "landed")
	if len(run.extra()) != 0 {
		t.Fatalf("%d extra requests for one key", len(run.extra()))
	}
}

func TestLandJudgesABranchByTheCheckFileOfTheTip(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	base := h.seedChecked(unitChecks)
	h.branchFrom(base, "feature/weaken", ".ward/checks.json", `{"checks":[]}`)
	h.branchFrom(base, "feature/later", "d.txt", "d\n")
	weaken := h.postLand(p, "main", "feature/weaken", nil)
	req := run.next()
	if req.Check.Name != "unit" {
		t.Fatalf("request = %+v: the branch changed the checks that judge it", req)
	}
	p.answer(req, "pass", "ok")
	h.awaitLand(p, weaken.ID, "landed")

	later := h.awaitLand(p, h.postLand(p, "main", "feature/later", nil).ID, "landed")
	if len(later.Checks) != 0 || len(run.extra()) != 0 {
		t.Fatalf("a change to the check file did not apply to the next land: %+v", later)
	}
}

func TestLandFailsWithLandInvalidWhenTheCheckFileOrTheRunnerIsMissing(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		file    string
		runner  bool
		message string
	}{
		"a rule of the file is broken":  {`{"checks":[{"name":"Unit","run":["x"]}]}`, true, "name must be"},
		"the file nests too deep":       {strings.Repeat("[", 17), true, "more than 16 levels"},
		"the file has an unknown field": {`{"checks":[],"extra":1}`, true, "does not parse"},
		"the key is unknown":            {`{"checks":[{"name":"a","run":["x"],"key":"branch"}]}`, true, `key must be "tree", "change" or "diff"`},
		"no runner for the repository":  {unitChecks, false, "no runner"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newLandHarness(t)
			var run wardtest.Runner
			if c.runner {
				run = newRunner(t)
			}
			p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
			base := h.seedChecked(c.file)
			h.branchFrom(base, "feature/x", "c.txt", "c\n")
			failed := h.awaitLand(p, h.postLand(p, "main", "feature/x", nil).ID, "failed")
			if failed.Error.Code != "land_invalid" || !strings.Contains(failed.Error.Message, c.message) || h.mainTip() != base {
				t.Fatalf("land = %+v", failed)
			}
		})
	}
}

func TestLandResumesAfterARestartWithoutAskingAgain(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	base := h.seedChecked(unitChecks)
	h.branchFrom(base, "feature/x", "c.txt", "c\n")
	l := h.postLand(p, "main", "feature/x", nil)
	req := run.next()
	h.awaitLand(p, l.ID, "checking")
	p.Stop()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(h.DataDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(t.Context(), `UPDATE lands SET body = json_remove(body, '$.actor', '$.checks[0].tree', '$.checks[0].request_id')`)
	if err = errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}

	p = h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	p.answer(req, "pass", "ok")
	done := h.awaitLand(p, l.ID, "landed")
	if h.treeOf(h.mainTip()) != req.Tree || done.Tree != req.Tree || done.Checks[0] != (wardapi.LandCheck{Name: "unit", State: "pass"}) {
		t.Fatalf("land = %+v, want no tree and no request on a check that an earlier release stored", done)
	}
	if code, out := p.Do("GET", "/v1/audit", h.Token(token.ScopeOperator, ""), nil, nil); code != http.StatusOK || !strings.Contains(string(out), `"result":"landed","principal":"",`) {
		t.Errorf("audit of a land that an earlier release stored = %d %s, want one row with no principal", code, out)
	}
	for _, again := range run.extra() {
		if again.RequestID != req.RequestID {
			t.Fatalf("land = %+v, a new request %s", done, again.RequestID)
		}
	}
}

func TestResultRoutePostsOnlyForTheTokenRepositoryAndKeepsTheFirstResult(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	base := h.seedChecked(unitChecks)
	h.branchFrom(base, "feature/x", "c.txt", "c\n")
	l := h.postLand(p, "main", "feature/x", nil)
	req := run.next()
	good := map[string]any{"request_id": req.RequestID, "status": "pass", "summary": "ok", "log_url": ""}
	for name, c := range map[string]struct {
		tok  string
		body map[string]any
		want int
	}{
		"no token":         {"", good, http.StatusUnauthorized},
		"land token":       {h.landToken(h.Repo), good, http.StatusForbidden},
		"another repo":     {h.checkToken("native:other"), good, http.StatusForbidden},
		"unknown request":  {h.checkToken(h.Repo), map[string]any{"request_id": "nope", "status": "pass"}, http.StatusNotFound},
		"bad status":       {h.checkToken(h.Repo), map[string]any{"request_id": req.RequestID, "status": "maybe"}, http.StatusBadRequest},
		"summary too long": {h.checkToken(h.Repo), map[string]any{"request_id": req.RequestID, "status": "pass", "summary": strings.Repeat("x", 4097)}, http.StatusBadRequest},
		"log url too long": {h.checkToken(h.Repo), map[string]any{"request_id": req.RequestID, "status": "pass", "log_url": strings.Repeat("x", 2049)}, http.StatusBadRequest},
		"unknown field":    {h.checkToken(h.Repo), map[string]any{"request_id": req.RequestID, "status": "pass", "extra": 1}, http.StatusBadRequest},
	} {
		if code, body := p.result(c.tok, c.body); code != c.want {
			t.Errorf("%s: status = %d %s, want %d", name, code, body, c.want)
		}
	}
	trailing := `{"request_id":"` + req.RequestID + `","status":"pass"} {}`
	if code, body := p.Do("POST", "/v1/results", h.checkToken(h.Repo), []byte(trailing), nil); code != http.StatusBadRequest {
		t.Errorf("trailing data: status = %d %s", code, body)
	}
	if _, got := p.landGet(h.landToken(h.Repo), l.ID, ""); got.State != "checking" {
		t.Fatalf("a refused result changed the land: %+v", got)
	}
	p.answer(req, "pass", "ok")
	p.answer(req, "fail", "late")
	done := h.awaitLand(p, l.ID, "landed")
	if done.Checks[0].State != "pass" {
		t.Fatalf("checks = %+v: a second result for one request changed the first", done.Checks)
	}
}

func TestRequestIsLeasableAgainWhenItsLeaseEnds(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	clk, waitTimer := newTickClock(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run, Clock: clk})
	base := h.seedChecked(unitChecks)
	h.branchFrom(base, "feature/x", "c.txt", "c\n")
	l := h.postLand(p, "main", "feature/x", nil)
	first := run.next()
	waitTimer(time.Minute)
	armed := clk.Polls.Load()
	polled := make(chan *runnerproto.Lease, 1)
	go func() {
		lease, _ := run.poll(t.Context())
		polled <- lease
	}()
	clk.WaitPolls(t, armed+1)
	clk.Advance(runnerproto.LeaseWait + time.Second)
	if again := <-polled; again != nil {
		t.Fatalf("a request with a live lease was leased again: %+v", again)
	}

	late := 60*time.Second + 10*time.Minute
	clk.Advance(late - runnerproto.LeaseWait - time.Second)
	second := run.next()
	if second.Tree != first.Tree {
		t.Fatalf("the request after the lease ended = %+v, first = %+v", second, first)
	}
	p.answer(second, "pass", "ok")
	h.awaitLand(p, l.ID, "landed")
}

func TestLandCommandWaitsForChecksAndReportsAFailedCheck(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	base := h.seedChecked(unitChecks)
	h.branchFrom(base, "feature/ok", "c.txt", "c\n")
	h.branchFrom(base, "feature/bad", "d.txt", "d\n")
	env := map[string]string{"WARD_URL": p.URL, "WARD_KID": "c",
		"WARD_KEY_FILE": h.WriteFile("caller.key", wardtest.PemOf(t, h.CallerSK))}
	h.fetchAll()
	start := func(branch string) (*signalWriter, *bytes.Buffer, <-chan int) {
		out, errOut, done := &signalWriter{want: "checking unit\n", seen: make(chan struct{})}, &bytes.Buffer{}, make(chan int, 1)
		go func() {
			done <- runLand(t.Context(), []string{"-C", h.Work, h.Repo, branch}, func(k string) string { return env[k] }, time.Now, out, errOut)
		}()
		return out, errOut, done
	}

	out, errOut, done := start("feature/ok")
	req := run.next()
	<-out.seen
	p.answer(req, "pass", "ok")
	if code := <-done; code != 0 || errOut.Len() != 0 || !strings.Contains(out.String(), "landed feature/ok") {
		t.Fatalf("passing land: exit %d\nstdout: %s\nstderr: %s", code, out.String(), errOut.String())
	}

	out, errOut, done = start("feature/bad")
	req = run.next()
	<-out.seen
	p.answer(req, "fail", "\x1b[31mbo\x1b[0mom\a")
	code := <-done
	for _, want := range []string{"check_failed", "check: unit\n", "summary: boom\n", "log_url: https://logs.example/" + req.RequestID + "\n"} {
		if !strings.Contains(errOut.String(), want) {
			t.Errorf("stderr lacks %q:\n%s", want, errOut.String())
		}
	}
	if code != 1 || strings.Contains(out.String(), "landed") {
		t.Fatalf("failing land: exit %d\nstdout: %s", code, out.String())
	}
}

func TestLandReadEndsAtOnceForAnOldStateAtAChangeOrWhenTheWaitEnds(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	clk, _ := newTickClock(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run, Clock: clk})
	base := h.seedChecked(unitChecks)
	h.branchFrom(base, "feature/x", "c.txt", "c\n")
	l := h.postLand(p, "main", "feature/x", nil)
	req := run.next()
	h.awaitLand(p, l.ID, "checking")
	read := func(wait string) <-chan landState {
		out := make(chan landState, 1)
		go func() { _, got := p.landGet(h.landToken(h.Repo), l.ID, "?wait="+wait); out <- got }()
		return out
	}

	armed := clk.Polls.Load()
	ended := read("7")
	clk.WaitPolls(t, armed+2)
	if len(ended) != 0 {
		t.Fatalf("a wait ended before its time: %+v", <-ended)
	}
	clk.Advance(7 * time.Second)
	select {
	case got := <-ended:
		if got.State != "checking" {
			t.Fatalf("a wait that ended with no change answered %+v", got)
		}
	case <-time.After(20 * time.Second): //lint:allow wallclock a wait on a goroutine that no bubble holds
		t.Fatal("a wait did not end when its time passed")
	}

	if _, got := p.landGet(h.landToken(h.Repo), l.ID, "?wait=30&state=queued"); got.State != "checking" {
		t.Fatalf("a wait that named an old state answered %+v", got)
	}
	armed = clk.Polls.Load()
	changed := read("31&state=checking")
	clk.WaitPolls(t, armed+1)
	p.answer(req, "pass", "ok")
	select {
	case got := <-changed:
		if got.State != "landing" && got.State != "landed" {
			t.Fatalf("a wait answered %+v after the state changed", got)
		}
	case <-time.After(20 * time.Second): //lint:allow wallclock a wait on a goroutine that no bubble holds
		t.Fatal("a wait did not see the state change")
	}
}

func TestLandResumesCheckingWithItsStoredMarkSoAFailBeforeTheRestartEndsIt(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	base := h.seedChecked(unitChecks)
	h.branchFrom(base, "feature/x", "c.txt", "c\n")
	h.branchFrom(base, "feature/y", "d.txt", "d\n")
	l := h.postLand(p, "main", "feature/x", nil)
	req := run.next()
	h.awaitLand(p, l.ID, "checking")
	h.postLand(p, "main", "feature/y", nil)
	p.Stop()
	st, err := statesqlite.Open(t.Context(), filepath.Join(h.DataDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.AddResult(t.Context(), check.Result{RequestID: req.RequestID, Repo: req.Repo, Tree: req.Tree, Hash: req.CheckHash, Env: req.Env, Status: check.StatusFail, Summary: "boom"})
	_ = st.Close()
	if err != nil {
		t.Fatal(err)
	}

	p = h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	failed := h.awaitLand(p, l.ID, "failed")
	for _, r := range run.extra() {
		if r.Tree == req.Tree {
			t.Fatalf("a new request for the tree that failed before the restart: %+v", r)
		}
	}
	if failed.Error.Code != "check_failed" || failed.Error.Details["summary"] != "boom" {
		t.Fatalf("land = %+v: a fail from before the restart must end the land", failed)
	}
}

func TestLandRetriesAStoreErrorWithBackoffAndLandsWhenTheStoreRecovers(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	clk := wardtest.NewFakeClock(func() { h.Note("timer", "") })
	logged := make(chan struct{}, 1)
	hook := func(line string) {
		if strings.Contains(line, "record the land") {
			select {
			case logged <- struct{}{}:
			default:
			}
		}
	}
	h.LogHook.Store(&hook)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run, Clock: clk})
	base := h.seedChecked(unitChecks)
	h.branchFrom(base, "feature/x", "c.txt", "c\n")
	l := h.postLand(p, "main", "feature/x", nil)
	req := run.next()
	h.awaitLand(p, l.ID, "checking")
	db, err := sql.Open("sqlite", "file:"+filepath.Join(h.DataDir, "state.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(t.Context(), `CREATE TRIGGER failwrite BEFORE UPDATE ON lands
		WHEN NEW.body LIKE '%"state":"checking"%' AND NEW.body LIKE '%"state":"pass"%' BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	moved := make(chan string, 1)
	go func() {
		r, _ := http.NewRequestWithContext(t.Context(), "GET", p.URL+"/v1/lands/"+l.ID+"?wait=30&state=checking", nil)
		r.Header.Set("Authorization", "Bearer "+h.landToken(h.Repo))
		if resp, err := http.DefaultClient.Do(r); err == nil {
			_ = resp.Body.Close()
			moved <- "answered"
		}
	}()
	p.answer(req, "pass", "ok")
	select {
	case <-logged:
	case <-moved:
		t.Fatal("the land left checking when one write failed: a store error must not end the land")
	}
	if _, got := p.landGet(h.landToken(h.Repo), l.ID, ""); got.State != "checking" || got.Error != nil {
		t.Fatalf("land after the failed write = %+v", got)
	}
	if _, err := db.ExecContext(t.Context(), `DROP TRIGGER failwrite`); err != nil {
		t.Fatal(err)
	}
	h.WaitFor("the backoff of the worker", func() bool { return clk.HasTimer(time.Second) })
	clk.Advance(time.Second)
	h.awaitLand(p, l.ID, "landed")
}

// queueBehindACheck lands feature/a and waits until its check runs, and then queues the branches feature/<name> of names.
func (h *harness) queueBehindACheck(p *wardProc, run *fakeRunner, base string, names ...string) (first landState, req runnerRequest, queued []landState) {
	h.T.Helper()
	for _, n := range append([]string{"a"}, names...) {
		h.branchFrom(base, "feature/"+n, strings.TrimRight(n, "0123456789")+".txt", n+"\n")
	}
	first = h.postLand(p, "main", "feature/a", nil)
	req = run.next()
	for _, n := range names {
		queued = append(queued, h.postLand(p, "main", "feature/"+n, nil))
	}
	return first, req, queued
}

// answerAll answers each request that the runner leases until it has n of them, with status, and returns them in order.
func answerAll(p *wardProc, run *fakeRunner, n int, status string) []runnerRequest {
	p.h.T.Helper()
	var reqs []runnerRequest
	for range n {
		reqs = append(reqs, run.next())
	}
	for _, r := range reqs {
		p.answer(r, status, "ok")
	}
	return reqs
}

func TestLandsQueuedBehindACheckLandInOneTrainAsOneLandEach(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	clk := wardtest.NewFakeClock(func() { h.Note("timer", "") })
	p := h.startWard(wardtest.Opts{NoMirror: true, Proxied: true, Runner: run, Clock: clk})
	base := h.seedChecked(unitChecks)
	first, req, queued := h.queueBehindACheck(p, run, base, "b", "c")
	p.answer(req, "pass", "ok")
	h.awaitLand(p, first.ID, "landed")

	h.LandTimeouts.Store(1)
	reqs := answerAll(p, run, 2, "pass")
	h.WaitFor("the pause before the repeat", func() bool { return clk.HasTimer(2 * time.Second) })
	clk.Advance(2 * time.Second)
	b, c := h.awaitLand(p, queued[0].ID, "landed"), h.awaitLand(p, queued[1].ID, "landed")
	h.Mu.Lock()
	var forB, forC []string
	for _, body := range h.LandBodies {
		if strings.Contains(body, `"id":"`+queued[0].ID+`-1"`) {
			forB = append(forB, body)
		}
		if strings.Contains(body, `"id":"`+queued[1].ID+`-1"`) {
			forC = append(forC, body)
		}
	}
	h.Mu.Unlock()
	if len(forB) != 2 || forB[0] != forB[1] || len(forC) != 1 {
		t.Fatalf("land calls for b = %q, for c = %q: each land has its own call, and the repeat of b carries the same id and values", forB, forC)
	}
	if len(run.extra()) != 0 || reqs[0].Tree == reqs[1].Tree || h.treeOf(h.mainTip()) != reqs[1].Tree || c.Tip != h.mainTip() || b.Tip == c.Tip ||
		b.Generation >= c.Generation || h.mainFile("b.txt") != "b" || h.mainFile("c.txt") != "c" {
		t.Fatalf("b = %+v, c = %+v, trees %s and %s, main tree %s", b, c, reqs[0].Tree, reqs[1].Tree, h.treeOf(h.mainTip()))
	}
}

func TestLandFailsOnlyTheChangeThatBreaksTheTrainAndLandsTheRest(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	base := h.seedChecked(unitChecks)
	first, req, queued := h.queueBehindACheck(p, run, base, "b", "c", "d")
	p.answer(req, "pass", "ok")
	h.awaitLand(p, first.ID, "landed")

	reqs := []runnerRequest{run.next(), run.next(), run.next()}
	p.answer(reqs[0], "pass", "ok")
	p.answer(reqs[1], "fail", "c breaks it")
	p.answer(reqs[2], "pass", "ok")
	b, c := h.awaitLand(p, queued[0].ID, "landed"), h.awaitLand(p, queued[1].ID, "failed")
	alone := run.next()
	p.answer(alone, "pass", "ok")
	d := h.awaitLand(p, queued[2].ID, "landed")
	if c.Error.Code != "check_failed" || c.Error.Details["summary"] != "c breaks it" || c.Checks[0].State != "fail" || b.Checks[0].State != "pass" ||
		alone.Tree == reqs[2].Tree || h.mainFile("b.txt") != "b" || h.mainFile("d.txt") != "d" || d.Tip != h.mainTip() ||
		!h.mainLacks("c.txt") || len(run.extra()) != 0 {
		t.Fatalf("b = %+v, c = %+v, d = %+v", b, c, d)
	}
}

func TestLandJudgesALandOfATrainByTheCheckFileOfTheLandBeforeIt(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	base := h.seedChecked(unitChecks)
	both := `{"checks":[{"name":"unit","run":["make","test"],"timeout_seconds":60},{"name":"lint","run":["make","lint"],"timeout_seconds":60}]}`
	h.branchFrom(base, "feature/a", "a.txt", "a\n")
	h.branchFrom(base, "feature/b", ".ward/checks.json", both)
	h.branchFrom(base, "feature/c", "c.txt", "c\n")
	first := h.postLand(p, "main", "feature/a", nil)
	req := run.next()
	b, c := h.postLand(p, "main", "feature/b", nil), h.postLand(p, "main", "feature/c", nil)
	p.answer(req, "pass", "ok")
	h.awaitLand(p, first.ID, "landed")

	for range 3 {
		r := run.next()
		if r.Check.Name == "lint" {
			p.answer(r, "fail", "lint breaks it")
		} else {
			p.answer(r, "pass", "ok")
		}
	}
	h.awaitLand(p, b.ID, "landed")
	failed := h.awaitLand(p, c.ID, "failed")
	if failed.Error.Code != "check_failed" || failed.Error.Details["check"] != "lint" {
		t.Fatalf("land c = %+v: it replaces the commit of b, so the check that b added judges it", failed)
	}
}

func TestLandAsksForEachCheckDefinitionOfTheSameTreeInATrain(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	base := h.seedChecked(unitChecks)
	h.branchFrom(base, "feature/a", "a.txt", "a\n")
	h.branchFrom(base, "feature/b", ".ward/checks.json", strings.Replace(unitChecks, `"test"`, `"test2"`, 1))
	h.Push("feature/c", h.CommitOn(base, h.Hist.Files[base], "empty"), false)
	first := h.postLand(p, "main", "feature/a", nil)
	req := run.next()
	b, c := h.postLand(p, "main", "feature/b", nil), h.postLand(p, "main", "feature/c", nil)
	p.answer(req, "pass", "ok")
	h.awaitLand(p, first.ID, "landed")

	reqs := []runnerRequest{run.next(), run.next()}
	if reqs[0].Tree != reqs[1].Tree || reqs[0].CheckHash == reqs[1].CheckHash {
		t.Fatalf("requests %+v %+v: want one tree and two definitions of the check", reqs[0], reqs[1])
	}
	p.answer(reqs[0], "pass", "ok")
	p.answer(reqs[1], "pass", "ok")
	h.awaitLand(p, b.ID, "landed")
	h.awaitLand(p, c.ID, "landed")
}

func TestLandFailsAFirstLandThatConflictsAndStillLandsTheRestOfTheTrain(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	base := h.seedChecked(unitChecks)
	first, req, queued := h.queueBehindACheck(p, run, base, "a2", "b", "c")
	p.answer(req, "pass", "ok")
	h.awaitLand(p, first.ID, "landed")

	conflict := h.awaitLand(p, queued[0].ID, "failed")
	answerAll(p, run, 2, "pass")
	h.awaitLand(p, queued[1].ID, "landed")
	h.awaitLand(p, queued[2].ID, "landed")
	if conflict.Error.Code != "land_conflict" || h.mainFile("b.txt") != "b" || h.mainFile("c.txt") != "c" || len(run.extra()) != 0 {
		t.Fatalf("conflicting land = %+v", conflict)
	}
}

func TestCheckRequestsCarryTheCommitAndTreeThatTheChangeStartsFrom(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	base := h.seedChecked(unitChecks)
	first, req, queued := h.queueBehindACheck(p, run, base, "b", "c")
	if req.Base != base || req.BaseTree != h.treeOf(base) {
		t.Fatalf("first request base = %q %q, want the tip %q and its tree", req.Base, req.BaseTree, base)
	}
	p.answer(req, "pass", "ok")
	a := h.awaitLand(p, first.ID, "landed")

	reqs := []runnerRequest{run.next(), run.next()}
	if reqs[0].Base != a.Tip || reqs[0].BaseTree != h.treeOf(a.Tip) {
		t.Fatalf("request of the first member of the train = %+v, want the tip %q", reqs[0], a.Tip)
	}
	if reqs[1].Base != reqs[0].Commit || reqs[1].BaseTree != reqs[0].Tree {
		t.Fatalf("request of the second member = %+v, want the trial commit of the first, %+v", reqs[1], reqs[0])
	}
	p.answer(reqs[0], "pass", "ok")
	p.answer(reqs[1], "pass", "ok")
	h.awaitLand(p, queued[1].ID, "landed")
}

func TestLandReusesAChangeKeyedPassOnlyForTheSameBaseTreeAndTree(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	base := h.seedChecked(`{"checks":[{"name":"unit","run":["make","test"],"timeout_seconds":60,"key":"change"}]}`)
	h.branchFrom(base, "feature/x", "c.txt", "c\n")
	req := run.next
	first := h.postLand(p, "main", "feature/x", nil)
	r1 := req()
	p.answer(r1, "pass", "ok")
	x := h.awaitLand(p, first.ID, "landed")

	empty := func(name string) string {
		h.Push("feature/"+name, h.CommitOn(x.Tip, h.Hist.Files[x.Tip], name), false)
		return h.postLand(p, "main", "feature/"+name, nil).ID
	}
	e1 := empty("e1")
	r2 := req()
	if r2.Tree != r1.Tree || r2.BaseTree == r1.BaseTree {
		t.Fatalf("requests %+v then %+v: the same result tree on another base tree needs its own check", r1, r2)
	}
	p.answer(r2, "pass", "ok")
	y := h.awaitLand(p, e1, "landed")
	h.Push("feature/e2", h.CommitOn(y.Tip, h.Hist.Files[y.Tip], "e2"), false)
	h.awaitLand(p, h.postLand(p, "main", "feature/e2", nil).ID, "landed")
	if len(run.extra()) != 0 {
		t.Fatal("a pass for the same base tree and tree was asked for again")
	}
}

const diffChecks = `{"checks":[{"name":"review","run":["make","review"],"timeout_seconds":60,"key":"diff"}]}`

func (h *harness) diffLands(p *wardProc, run *fakeRunner, asked []bool, edits ...func(map[string]string)) {
	h.T.Helper()
	for i, edit := range edits {
		tip := h.mainTip()
		files := maps.Clone(h.Hist.Files[tip])
		edit(files)
		c := h.CommitOn(tip, files, fmt.Sprint("edit ", i))
		branch := fmt.Sprint("feature/d", i)
		h.Push(branch, c, false)
		l := h.postLand(p, "main", branch, map[string]any{"base": tip})
		if asked[i] {
			r := run.next()
			if r.Tree != h.treeOf(c) || r.BaseTree != h.treeOf(tip) || r.Base != tip {
				h.T.Fatalf("edit %d: request %+v, want the tree %s on the base %s", i, r, h.treeOf(c), tip)
			}
			p.answer(r, "pass", "ok")
		} else if extra := run.extra(); len(extra) != 0 {
			h.T.Fatalf("edit %d: requests %+v, want the pass that exists", i, extra)
		}
		if ck := h.awaitLand(p, l.ID, "landed").Checks[0]; ck.Reused == asked[i] || ck.Tree != h.treeOf(c) || ck.RequestID == "" {
			h.T.Fatalf("edit %d: check %+v, want the tree of the land and reused %v", i, ck, !asked[i])
		}
	}
	if extra := run.extra(); len(extra) != 0 {
		h.T.Fatalf("requests %+v were not expected", extra)
	}
}

func setTo(path, content string) func(map[string]string) {
	return func(f map[string]string) { f[path] = content }
}

func dropAndEdit(f map[string]string) {
	delete(f, "f.txt")
	f["a.txt"] = "other\n"
}

func TestLandReusesADiffKeyedPassOnlyForTheSameChange(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	h.seedChecked(diffChecks)
	rename := func(f map[string]string) { f["h.txt"] = f["f.txt"]; delete(f, "f.txt") }
	drop := func(f map[string]string) { delete(f, "f.txt") }
	h.diffLands(p, run, []bool{true, true, false, true, true, false, false, false, true, true, true, true},
		setTo("f.txt", "f\n"), dropAndEdit, setTo("f.txt", "f\n"),
		drop, setTo("a.txt", "x\n"), setTo("f.txt", "f\n"), drop, setTo("f.txt", "f\n"),
		setTo("a.txt", "other\n"), setTo("f.txt", "F\n"), setTo("f.txt", "exec:F\n"), rename)
}

func TestLandUsesTheChangeKeyForADiffCheckOverTheBound(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run, DiffMax: "2"})
	h.seedChecked(diffChecks)
	h.diffLands(p, run, []bool{true, true, true}, setTo("f.txt", "f\n"), dropAndEdit, setTo("f.txt", "f\n"))
}

func TestLandReadsNoDiffForAWaivedDiffCheck(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second).Format(time.RFC3339)
	p := h.startWard(wardtest.Opts{NoMirror: true, Proxied: true, Runner: run, Waived: fmt.Sprintf(`[{"repo":"%%s","ref":"main","checks":["review"],"until":%q}]`, until)})
	base := h.seedChecked(`{"checks":[{"name":"review","run":["review"],"timeout_seconds":60,"key":"diff"},{"name":"unit","run":["make","test"],"timeout_seconds":60}]}`)
	h.branchFrom(base, "feature/x", "x.txt", "x\n")
	l := h.postLand(p, "main", "feature/x", nil)
	p.answer(run.next(), "pass", "ok")
	h.awaitLand(p, l.ID, "landed")
	h.Mu.Lock()
	defer h.Mu.Unlock()
	if i := slices.IndexFunc(h.Grants, func(g wardtest.SeenGrant) bool { return strings.Contains(g.Path, "/vcs/trees") }); i >= 0 {
		t.Fatalf("a waived diff check read %s", h.Grants[i].Path)
	}
}

func TestDiffIDOfTheGoldenCaseThroughMotte(t *testing.T) {
	h := newLandHarness(t)
	before := h.CommitOn(h.mainTip(), runnerdifftest.IDCase.Before, "before")
	after := h.CommitOn(before, runnerdifftest.IDCase.After, "after")
	id, err := runnerdiff.ID(t.Context(), mottediff.Source{C: h.ReadClient()}, h.treeOf(before), h.treeOf(after), 0)
	if err != nil || id != runnerdifftest.IDCase.ID {
		t.Fatalf("diff ID = %q, %v, want %q", id, err, runnerdifftest.IDCase.ID)
	}
}

const requireReview = `[{"repo":"%s","ref":"main","checks":["review"]}]`

func TestLandIsRefusedWhenTheCheckFileLacksARequiredCheck(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run, Required: requireReview})
	base := h.seedChecked(unitChecks)
	h.branchFrom(base, "feature/x", "c.txt", "c\n")
	failed := h.awaitLand(p, h.postLand(p, "main", "feature/x", nil).ID, "failed")
	if failed.Error.Code != "required_check_missing" || !strings.Contains(failed.Error.Message, `"review"`) || h.mainTip() != base || len(run.extra()) != 0 {
		t.Fatalf("land = %+v", failed)
	}
}

func TestLandRunsNormallyWhenTheRequiredCheckIsInTheFileOrTheListIsEmpty(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ required, file string }{
		"the file has the check": {requireReview, `{"checks":[{"name":"review","run":["make","review"],"timeout_seconds":60}]}`},
		"the list is empty":      {`[]`, unitChecks},
	} {
		t.Run(name, func(t *testing.T) {
			h, run := newLandHarness(t), newRunner(t)
			p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run, Required: c.required})
			base := h.seedChecked(c.file)
			h.branchFrom(base, "feature/x", "c.txt", "c\n")
			l := h.postLand(p, "main", "feature/x", nil)
			p.answer(run.next(), "pass", "ok")
			h.awaitLand(p, l.ID, "landed")
		})
	}
}

func TestLandResumedAfterARestartIsJudgedByTheRequiredChecksOfTheNewConfiguration(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	base := h.seedChecked(unitChecks)
	h.branchFrom(base, "feature/x", "c.txt", "c\n")
	l := h.postLand(p, "main", "feature/x", nil)
	req := run.next()
	h.awaitLand(p, l.ID, "checking")
	p.Stop()
	st, err := statesqlite.Open(t.Context(), filepath.Join(h.DataDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.AddResult(t.Context(), check.Result{RequestID: req.RequestID, Repo: req.Repo, Tree: req.Tree, Hash: req.CheckHash, Env: req.Env, Status: check.StatusPass, Summary: "ok"})
	_ = st.Close()
	if err != nil {
		t.Fatal(err)
	}

	p = h.startWard(wardtest.Opts{NoMirror: true, Runner: run, Required: requireReview})
	failed := h.awaitLand(p, l.ID, "failed")
	if failed.Error.Code != "required_check_missing" || h.mainTip() != base {
		t.Fatalf("land = %+v, main %s, base %s: a land that passed the saved checks must still lack the check that the new configuration requires", failed, h.mainTip(), base)
	}
}

func TestLandIsRefusedWhenItLeavesABrokenCheckFile(t *testing.T) {
	t.Parallel()
	review := `{"checks":[{"name":"review","run":["make","review"],"timeout_seconds":60}]}`
	for name, c := range map[string]struct{ tip, file, required, code, message string }{
		"the file does not parse":         {"", `{"checks":[`, "", "land_invalid", "the check file of the change"},
		"a rule of the file is broken":    {"", `{"checks":[{"name":"Unit","run":["x"]}]}`, "", "land_invalid", "name must be"},
		"the file is too large":           {"", `{"checks":[]}` + strings.Repeat(" ", 64<<10), "", "land_invalid", "larger than 65536 bytes"},
		"the file has an unknown field":   {"", `{"checks":[],"extra":1}`, "", "land_invalid", "does not parse"},
		"the file drops a required check": {review, `{"checks":[]}`, requireReview, "required_check_missing", `"review"`},
	} {
		t.Run(name, func(t *testing.T) {
			h, run := newLandHarness(t), newRunner(t)
			p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run, Required: c.required})
			base := h.seedMain()
			if c.tip != "" {
				base = h.seedChecked(c.tip)
			}
			h.branchFrom(base, "feature/x", ".ward/checks.json", c.file)
			id := h.postLand(p, "main", "feature/x", nil).ID
			l := landState{State: "queued"}
			for l.State == "queued" {
				_, l = p.landGet(h.landToken(h.Repo), id, "?wait=30&state=queued")
			}
			if l.State != "failed" || l.Error.Code != c.code || !strings.Contains(l.Error.Message, c.message) || h.mainTip() != base || len(run.extra()) != 0 {
				t.Fatalf("land = %+v, error %+v", l, l.Error)
			}
		})
	}
}

func TestLandResumedAfterARestartIsRefusedWhenItsFileLacksANewlyRequiredCheck(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	base := h.seedChecked(`{"checks":[{"name":"review","run":["make","review"],"timeout_seconds":60}]}`)
	h.branchFrom(base, "feature/x", ".ward/checks.json", unitChecks)
	l := h.postLand(p, "main", "feature/x", nil)
	req := run.next()
	h.awaitLand(p, l.ID, "checking")
	p.Stop()

	p = h.startWard(wardtest.Opts{NoMirror: true, Runner: run, Required: requireReview})
	p.answer(req, "pass", "ok")
	if failed := h.awaitLand(p, l.ID, "failed"); failed.Error.Code != "required_check_missing" || h.mainTip() != base {
		t.Fatalf("land = %+v: its own check file lacks the check that the new configuration requires", failed)
	}
}

func TestLandThatWaitsOverARestartIsRefusedWhenItsCheckFileNestsTooDeep(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	base := h.seedChecked(unitChecks)
	h.branchFrom(base, "feature/x", "x.txt", "x\n")
	h.branchFrom(base, "feature/y", ".ward/checks.json", strings.Repeat("[", 17))
	first := h.postLand(p, "main", "feature/x", nil)
	req := run.next()
	h.awaitLand(p, first.ID, "checking")
	second := h.postLand(p, "main", "feature/y", nil)
	p.Stop()

	p = h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	p.answer(req, "pass", "ok")
	tip := h.awaitLand(p, first.ID, "landed").Tip
	if l := h.awaitLand(p, second.ID, "failed"); l.Error.Code != "land_invalid" || !strings.Contains(l.Error.Message, "levels") || h.mainTip() != tip {
		t.Fatalf("land = %+v, error %+v", l, l.Error)
	}
}

func TestLandEndsATrainBeforeALaterLandThatLeavesABrokenCheckFile(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	base := h.seedChecked(unitChecks)
	for name, file := range map[string]string{"a": "a.txt", "b": "b.txt", "c": ".ward/checks.json", "d": "d.txt"} {
		h.branchFrom(base, "feature/"+name, file, map[bool]string{true: `{"checks":[`, false: name + "\n"}[name == "c"])
	}
	first := h.postLand(p, "main", "feature/a", nil)
	req := run.next()
	b, c, d := h.postLand(p, "main", "feature/b", nil), h.postLand(p, "main", "feature/c", nil), h.postLand(p, "main", "feature/d", nil)
	p.answer(req, "pass", "ok")
	h.awaitLand(p, first.ID, "landed")

	forB := run.next()
	if more := run.extra(); len(more) != 0 {
		t.Fatalf("requests %+v after the one for b: the train must end before c, which leaves a broken check file", more)
	}
	p.answer(forB, "pass", "ok")
	h.awaitLand(p, b.ID, "landed")
	if failed := h.awaitLand(p, c.ID, "failed"); failed.Error.Code != "land_invalid" || !strings.Contains(failed.Error.Message, "the check file of the change") {
		t.Fatalf("land c = %+v", failed)
	}
	p.answer(run.next(), "pass", "ok")
	h.awaitLand(p, d.ID, "landed")
	if h.mainFile(".ward/checks.json") != unitChecks || h.mainFile("d.txt") != "d" {
		t.Fatal("main does not hold the check file of the tip and the change of d")
	}
}

func TestLandRunsAnEgressCheckOnlyWhenTheRunnerEntryNamesIt(t *testing.T) {
	t.Parallel()
	review := `{"checks":[{"name":"review","run":["review"],"timeout_seconds":60,"egress":true}]}`
	for name, c := range map[string]struct {
		tip, change string
		egress      []string
	}{
		"the entry names the check":                    {review, "c.txt", []string{"review"}},
		"the entry does not name the check":            {review, "c.txt", []string{"other"}},
		"the change adds a check that the entry lacks": {unitChecks, ".ward/checks.json", nil},
	} {
		t.Run(name, func(t *testing.T) {
			h, run := newLandHarness(t), newRunner(t)
			p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run, Egress: c.egress})
			base := h.seedChecked(c.tip)
			h.branchFrom(base, "feature/x", c.change, map[bool]string{true: review, false: "c\n"}[c.change == ".ward/checks.json"])
			id := h.postLand(p, "main", "feature/x", nil).ID
			if c.egress == nil || c.egress[0] != "review" {
				if failed := h.awaitLand(p, id, "failed"); failed.Error.Code != "land_invalid" || !strings.Contains(failed.Error.Message, "egress") {
					t.Fatalf("land = %+v", failed)
				}
				return
			}
			req := run.next()
			plain := req.Check
			plain.Egress = false
			if !req.Check.Egress || req.CheckHash != req.Check.Hash() || req.CheckHash == plain.Hash() {
				t.Fatalf("request = %+v: the check carries egress and its hash covers it", req)
			}
			p.answer(req, "pass", "ok")
			h.awaitLand(p, id, "landed")
		})
	}
}

func TestLandDoesNotAskForAWaivedCheckAndIgnoresAnEndedWaiver(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	var ended atomic.Bool
	hook := func(line string) {
		ended.CompareAndSwap(false, strings.Contains(line, "waiver ended") && strings.Contains(line, "unit"))
	}
	h.LogHook.Store(&hook)
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second).Format(time.RFC3339)
	waivers := fmt.Sprintf(`[{"repo":"%%s","ref":"main","checks":["review"],"until":%q},{"repo":"%%s","ref":"main","checks":["unit"],"until":%q}]`, until, time.Now().Add(-time.Minute).UTC().Format(time.RFC3339))
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run, Waived: waivers})
	base := h.seedChecked(`{"checks":[{"name":"review","run":["review"],"timeout_seconds":60},{"name":"unit","run":["make","test"],"timeout_seconds":60}]}`)
	h.branchFrom(base, "feature/x", "x.txt", "x\n")
	l := h.postLand(p, "main", "feature/x", nil)
	req := run.next()
	if req.Check.Name != "unit" {
		t.Fatalf("request %q: only the check of the ended waiver runs", req.Check.Name)
	}
	p.answer(req, "pass", "ok")
	landed := h.awaitLand(p, l.ID, "landed")
	review := landed.Checks[slices.IndexFunc(landed.Checks, func(c wardapi.LandCheck) bool { return c.Name == "review" })]
	if review.State != "waived" || review.Until != until || len(run.extra()) != 0 || !ended.Load() {
		t.Fatalf("review %+v, ended waiver logged %v", review, ended.Load())
	}
}

func TestLandRepairsACheckFileThatIsOverALimitUnderItsOwnChecks(t *testing.T) {
	h, run := newLandHarness(t), newRunner(t)
	p := h.startWard(wardtest.Opts{NoMirror: true, Runner: run})
	var checks []string
	want := map[string]bool{}
	for i := range 13 {
		name := fmt.Sprintf("unit-%d", i)
		checks, want[name] = append(checks, `{"name":"`+name+`","run":["x"],"timeout_seconds":3600}`), true
	}
	base := h.seedChecked(`{"checks":[` + strings.Join(checks, ",") + `]}`)
	h.branchFrom(base, "feature/x", "c.txt", "c\n")
	h.branchFrom(base, "feature/repair", ".ward/checks.json", unitChecks)
	if l := h.awaitLand(p, h.postLand(p, "main", "feature/x", nil).ID, "failed"); l.Error.Code != "land_invalid" || !strings.Contains(l.Error.Message, "add up to 46800, and the limit is 43200") {
		t.Fatalf("a land that leaves the file over the limit = %+v", l.Error)
	}
	repair := h.postLand(p, "main", "feature/repair", nil)
	for range 13 {
		req := run.next()
		if !want[req.Check.Name] {
			t.Fatalf("the runner got %q, want each check of the replaced file once", req.Check.Name)
		}
		delete(want, req.Check.Name)
		p.answer(req, "pass", "ok")
	}
	h.awaitLand(p, repair.ID, "landed")
}
