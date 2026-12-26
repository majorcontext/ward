package main

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.majorcontext.com/ward/internal/dispatch/pull"
	"go.majorcontext.com/ward/internal/token"
	"go.majorcontext.com/ward/runnerproto"
)

func (p *wardProc) poll(kid string, iso runnerproto.Isolation) (int, runnerproto.Lease) {
	p.h.t.Helper()
	body, _ := json.Marshal(runnerproto.LeaseRequest{Isolation: iso})
	code, out := p.do("POST", runnerproto.LeasesPath, p.h.tokenAs(kid, token.ScopeRunner, ""), body, nil)
	var l runnerproto.Lease
	_ = json.Unmarshal(out, &l)
	return code, l
}

func (p *wardProc) resultAs(kid, requestID string) int {
	p.h.t.Helper()
	code, _ := p.result(p.h.tokenAs(kid, token.ScopeCheck, p.h.repo), map[string]any{"request_id": requestID, "status": "pass", "summary": "ok", "log_url": ""})
	return code
}

func TestPullRunnerLeasesACheckAndLandsOnItsResult(t *testing.T) {
	h := newLandHarness(t)
	p := h.startWard(wardOpts{noMirror: true, pullKids: []string{"c", "c2"}})
	base := h.seedChecked(unitChecks)
	h.branchFrom(base, "feature/x", "c.txt", "c\n")
	l := h.awaitLand(p, h.postLand(p, "main", "feature/x", nil).ID, "checking")

	for _, c := range []struct {
		kid  string
		iso  runnerproto.Isolation
		name string
	}{{"c", runnerproto.IsolationContainer, "a weaker sandbox than the minimum"}, {"c3", runnerproto.IsolationGVisor, "an unregistered runner"}} {
		if code, _ := p.poll(c.kid, c.iso); code != http.StatusForbidden {
			t.Errorf("poll of %s = %d, want 403", c.name, code)
		}
	}
	if code, _ := p.do("POST", runnerproto.LeasesPath, h.checkToken(h.repo), []byte(`{"isolation":"gvisor"}`), nil); code != http.StatusForbidden {
		t.Errorf("poll with a check token = %d, want 403", code)
	}
	code, lease := p.poll("c", runnerproto.IsolationGVisor)
	req := lease.Request
	if code != http.StatusOK || lease.LeaseID == "" || req.Repo != h.repo || req.Tree != l.Tree || req.Env != runnerEnv || req.Check.Name != "unit" || h.treeOf(req.Commit) != req.Tree {
		t.Fatalf("poll = %d, lease %+v, land %+v", code, lease, l)
	}
	for _, kid := range []string{"c2", "c3"} {
		if code := p.resultAs(kid, req.RequestID); code != http.StatusForbidden {
			t.Errorf("result of %s, which did not lease the request = %d, want 403", kid, code)
		}
	}
	if h.mainTip() != base {
		t.Fatal("main moved before the leasing runner posted a result")
	}
	if code := p.resultAs("c", req.RequestID); code != http.StatusOK {
		t.Fatalf("result of the leasing runner = %d", code)
	}
	if done := h.awaitLand(p, l.ID, "landed"); h.treeOf(h.mainTip()) != req.Tree || done.Checks[0].State != "pass" {
		t.Fatalf("landed = %+v", done)
	}
}

func TestRunnerRevokedByARestartCannotRenewOrPostForItsLease(t *testing.T) {
	h := newLandHarness(t)
	p := h.startWard(wardOpts{noMirror: true, pullKids: []string{"c", "c2"}})
	base := h.seedChecked(unitChecks)
	h.branchFrom(base, "feature/x", "c.txt", "c\n")
	l := h.awaitLand(p, h.postLand(p, "main", "feature/x", nil).ID, "checking")
	_, lease := p.poll("c", runnerproto.IsolationGVisor)
	renew := func(p *wardProc) int {
		code, _ := p.do("POST", runnerproto.RenewPath(lease.LeaseID), h.tokenAs("c", token.ScopeRunner, ""), []byte(`{}`), nil)
		return code
	}
	if code := renew(p); code != http.StatusOK {
		t.Fatalf("renew by the registered runner = %d", code)
	}
	p.stop()

	p = h.startWard(wardOpts{noMirror: true, pullKids: []string{"c2"}})
	if code := renew(p); code != http.StatusForbidden {
		t.Errorf("renew by a revoked runner = %d, want 403", code)
	}
	if code := p.resultAs("c", lease.Request.RequestID); code != http.StatusForbidden {
		t.Errorf("result of a revoked runner = %d, want 403", code)
	}
	if got := h.awaitLand(p, l.ID, "checking"); got.State != "checking" {
		t.Fatalf("land = %+v", got)
	}
}

func TestShutdownEndsAnOutstandingRunnerPollWithNoLeaseBeforeTheStoreCloses(t *testing.T) {
	h := newLandHarness(t)
	clk := newFakeClock(func() { h.note("timer", "") })
	p := h.startWard(wardOpts{noMirror: true, pullKids: []string{"c"}, clock: clk})
	codes := make(chan int, 1)
	go func() {
		code, _ := p.poll("c", runnerproto.IsolationGVisor)
		codes <- code
	}()
	h.waitFor("the poll to wait", func() bool { return clk.pending() >= 1 })
	p.stop()
	if code := <-codes; code != http.StatusNoContent {
		t.Fatalf("the poll ended with %d, want 204", code)
	}
}

func TestRunnerGrantReadsTheLeasedRepositoryOnlyWhileTheRunnerHoldsTheLease(t *testing.T) {
	h := newLandHarness(t)
	p := h.startWard(wardOpts{noMirror: true, pullKids: []string{"c", "c2"}})
	base := h.seedChecked(unitChecks)
	h.branchFrom(base, "feature/x", "c.txt", "c\n")
	h.awaitLand(p, h.postLand(p, "main", "feature/x", nil).ID, "checking")
	_, lease := p.poll("c", runnerproto.IsolationGVisor)
	grant := func(tok string) (int, runnerproto.Grant) {
		code, out := p.do("POST", runnerproto.GrantPath(lease.LeaseID), tok, nil, nil)
		var g runnerproto.Grant
		_ = json.Unmarshal(out, &g)
		return code, g
	}

	asked := time.Now()
	code, g := grant(h.tokenAs("c", token.ScopeRunner, ""))
	var claims struct{ Scope, Repo string }
	_, signed, _ := strings.Cut(g.Grant, ".")
	text, _, _ := strings.Cut(signed, ".")
	payload, _ := base64.RawURLEncoding.DecodeString(text)
	_ = json.Unmarshal(payload, &claims)
	if code != http.StatusOK || claims.Scope != "read" || claims.Repo != h.repo || g.Exp <= asked.Unix() || g.Exp > asked.Add(61*time.Second).Unix() {
		t.Fatalf("grant = %d %+v, claims %+v: want a read grant of the repository that lives at most 60 s", code, g, claims)
	}
	if c, err := h.motte.Client(g.Grant).Commit(t.Context(), lease.Request.Commit); err != nil || c.Tree != lease.Request.Tree {
		t.Fatalf("read the leased commit with the grant = %+v, %v", c, err)
	}
	for name, c := range map[string]struct {
		tok  string
		want int
	}{"another runner": {h.tokenAs("c2", token.ScopeRunner, ""), http.StatusGone}, "an unknown runner": {h.tokenAs("c3", token.ScopeRunner, ""), http.StatusForbidden}, "a check token": {h.checkToken(h.repo), http.StatusForbidden}} {
		if code, _ := grant(c.tok); code != c.want {
			t.Errorf("grant for %s = %d, want %d", name, code, c.want)
		}
	}
	if code := p.resultAs("c", lease.Request.RequestID); code != http.StatusOK {
		t.Fatalf("result = %d", code)
	}
	if code, _ := grant(h.tokenAs("c", token.ScopeRunner, "")); code != http.StatusGone {
		t.Fatalf("grant after the lease ended = %d, want 410", code)
	}
}

func TestMetricsCountTheOpenRequestsThatARunnerCouldLease(t *testing.T) {
	h := newLandHarness(t)
	clk := newFakeClock(func() { h.note("timer", "") })
	p := h.startWard(wardOpts{noMirror: true, pullKids: []string{"c"}, clock: clk})
	want := func(when, value string) {
		t.Helper()
		code, body := p.do("GET", "/metrics", "", nil, nil)
		_, rest, _ := strings.Cut(string(body), "\nward_checks_waiting ")
		if got, _, _ := strings.Cut(rest, "\n"); code != http.StatusOK || got != value {
			t.Errorf("%s: scrape = %d with %q waiting, want %q", when, code, got, value)
		}
	}
	want("no request", "0")
	base := h.seedChecked(unitChecks)
	h.branchFrom(base, "feature/x", "c.txt", "c\n")
	h.awaitLand(p, h.postLand(p, "main", "feature/x", nil).ID, "checking")
	if code, _ := p.poll("c", runnerproto.IsolationGVisor); code != http.StatusOK {
		t.Fatalf("poll = %d", code)
	}
	want("a live lease", "0")
	clk.advance(pull.LeaseTTL)
	want("a lease that ended without a result", "1")
	p.stop()

	p = h.startWard(wardOpts{noMirror: true, clock: clk})
	want("no runner entry for the repository", "0")
	db, err := sql.Open("sqlite", "file:"+filepath.Join(h.dataDir, "state.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	p.stop()
	p = h.startWard(wardOpts{noMirror: true, pullKids: []string{"c"}, clock: clk})
	if _, err := db.Exec(`ALTER TABLE check_leases RENAME TO gone`); err != nil {
		t.Fatal(err)
	}
	want("a store read that fails", "")
}
