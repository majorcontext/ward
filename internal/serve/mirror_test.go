package serve_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.majorcontext.com/motte/grant"
	"go.majorcontext.com/motte/meta"
	"go.majorcontext.com/motte/signing"

	"go.majorcontext.com/ward/internal/mirror"
	"go.majorcontext.com/ward/internal/serve"
	"go.majorcontext.com/ward/internal/token"
	"go.majorcontext.com/ward/internal/wardtest"
)

func (h *harness) waitTip(ref, want string) {
	h.T.Helper()
	h.WaitFor(ref+" at "+want, func() bool { return h.Remote.Tip("refs/heads/"+ref) == want })
}

func (h *harness) waitRef(p *wardtest.Proc, ref string, ok func(wardtest.RefView) bool) {
	h.T.Helper()
	h.WaitFor("status of "+ref, func() bool {
		r, found := p.Status().Ref(ref)
		return found && ok(r)
	})
}

// sameRefPartition returns two ref names of the repository that share an event partition.
func sameRefPartition(repo string) (string, string) {
	seen := map[int]string{}
	for i := range 200 {
		name := fmt.Sprintf("feature/n%d", i)
		p := meta.Partition(repo, name)
		if other, ok := seen[p]; ok {
			return other, name
		}
		seen[p] = name
	}
	panic("no two refs share a partition")
}

func TestMirrorFollowsRefsThroughTheirLife(t *testing.T) {
	h := newHarness(t)
	p := h.StartWard(wardtest.Opts{Refs: []string{"main", "feature/*"}})
	h.Skip()
	main, err := h.ReadClient().Ref(t.Context(), "main")
	if err != nil {
		t.Fatal(err)
	}
	h.waitTip("main", main.Commit)

	c1 := h.Commit("a.txt", "1")
	h.Push("feature/a", c1, false)
	h.Relay(p)
	h.waitTip("feature/a", c1)

	c2 := h.Commit("a.txt", "2")
	h.Push("feature/a", c2, false)
	h.Relay(p)
	h.waitTip("feature/a", c2)

	c3 := h.Amend("rewritten")
	h.Push("feature/a", c3, true)
	h.Relay(p)
	h.waitTip("feature/a", c3)
	h.waitRef(p, "feature/a", func(r wardtest.RefView) bool { return r.State == "synced" && r.Pushed == c3 })

	h.DeleteRef("feature/a")
	h.Relay(p)
	h.waitTip("feature/a", "")
	h.waitRef(p, "feature/a", func(r wardtest.RefView) bool { return r.State == "synced" && r.Pushed == "" })

	h.Push("feature/b", c3, false)
	h.Relay(p)
	h.waitTip("feature/b", c3)
	h.Remote.DeleteRef("refs/heads/feature/b")
	n := h.Count("reconcile")
	if code, _ := p.Do("POST", "/v1/mirrors/"+wardtest.MirrorName+"/reconcile", h.Token(token.ScopeOperator, ""), nil, nil); code != http.StatusAccepted {
		t.Fatalf("reconcile answered %d", code)
	}
	h.WaitFor("reconcile", func() bool { return h.Count("reconcile") > n })
	h.waitTip("feature/b", c3)

	clone, _ := filepath.Glob(filepath.Join(h.DataDir, "clones", "*.git"))
	if len(clone) != 1 {
		t.Fatalf("clones = %v", clone)
	}
	wardtest.Git(t, clone[0], "cat-file", "-e", c3)
	b := h.Count("batch")
	h.DeleteRef("feature/b")
	h.Relay(p)
	h.WaitFor("the delete batch", func() bool { return h.Count("batch") > b && h.Remote.Tip("refs/heads/feature/b") == "" })
	if err := wardtest.GitErr(clone[0], "cat-file", "-e", c3); err == nil {
		t.Fatal("the commit of the deleted ref is still in the clone")
	}
}

func TestMirrorReceiverRefusesForgeriesIgnoresRepeatsAndUnmatchedRefsAndKeepsOrder(t *testing.T) {
	h := newHarness(t)
	p := h.StartWard(wardtest.Opts{Refs: []string{"feature/*"}})
	h.Skip()
	c1 := h.Commit("a.txt", "1")
	h.Push("feature/a", c1, false)
	ev := h.Events()[0]
	body, _ := json.Marshal(ev)
	good := h.Sign(body)
	for name, sig := range map[string]string{
		"wrong secret": strings.Replace(good, good[len(good)-4:], "0000", 1), "no prefix": strings.TrimPrefix(good, "sha256="), "empty": "",
	} {
		code, out := p.Do("POST", "/v1/hooks/motte", "", body, map[string]string{"X-Motte-Signature": sig})
		if code != http.StatusUnauthorized || !strings.Contains(string(out), `"code":"unauthorized"`) {
			t.Errorf("%s: %d %s", name, code, out)
		}
	}
	tampered := append([]byte(nil), body...)
	tampered[len(tampered)-2] = '9'
	if code, _ := p.Do("POST", "/v1/hooks/motte", "", tampered, map[string]string{"X-Motte-Signature": good}); code != http.StatusUnauthorized {
		t.Errorf("tampered body answered %d", code)
	}
	if code, _ := p.Do("POST", "/v1/hooks/motte", "", make([]byte, 64<<10+1), nil); code != http.StatusBadRequest {
		t.Errorf("oversize body answered %d, want 400", code)
	}
	if _, found := p.Status().Ref("feature/a"); found {
		t.Fatal("a forged delivery stored a trigger")
	}
	if got := p.Metric(`ward_hook_events_total{result="bad_signature"}`); got != 4 {
		t.Fatalf("bad_signature = %v, want 4", got)
	}
	if code := p.Deliver(ev); code != http.StatusNoContent {
		t.Fatalf("the signed event answered %d", code)
	}
	h.waitTip("feature/a", c1)
	if code := p.Deliver(ev); code != http.StatusNoContent {
		t.Fatalf("a repeat answered %d, want 204", code)
	}
	if got := p.Metric(`ward_hook_events_total{result="repeat"}`); got != 1 {
		t.Fatalf("repeat events = %v, want 1", got)
	}

	h.Push("other/x", c1, false)
	h.Push("feature/y", c1, false)
	h.Relay(p)
	h.waitTip("feature/y", c1)
	if got := h.Remote.Tip("refs/heads/other/x"); got != "" {
		t.Fatalf("unmatched ref reached the remote at %s", got)
	}
	if _, found := p.Status().Ref("other/x"); found {
		t.Fatal("an unmatched ref has state")
	}

	var last string
	for i := range 5 {
		last = h.Commit("f.txt", fmt.Sprint(i))
		h.Push("feature/x", last, true)
	}
	evs := h.Events()
	if len(evs) != 5 {
		t.Fatalf("motte holds %d events for the ref, want 5", len(evs))
	}
	for i := len(evs) - 1; i >= 0; i-- {
		p.Deliver(evs[i])
	}
	h.waitTip("feature/x", last)
}

func TestMirrorReportsRemoteFailuresAndRecovers(t *testing.T) {
	h := newHarness(t)
	h.Http = true
	h.Remote.RejectRef("refs/heads/feature/bad")
	p := h.StartWard(wardtest.Opts{})
	h.Skip()
	c1 := h.Commit("a.txt", "1")
	h.Push("feature/bad", c1, false)
	h.Push("feature/good", c1, false)
	h.Relay(p)
	h.waitTip("feature/good", c1)
	h.waitRef(p, "feature/bad", func(r wardtest.RefView) bool {
		return r.State == "failing" && r.Failure == "remote_rejected" && r.Attempts >= 1
	})
	if got := h.Remote.Tip("refs/heads/feature/bad"); got != "" {
		t.Fatalf("the rejected ref is at %q", got)
	}
	if r, _ := p.Status().Ref("feature/bad"); strings.Contains(r.Message, "refused\n") || r.Message == "" {
		t.Fatalf("message = %q", r.Message)
	}
	if v := p.Status(); v.State != "failing" {
		t.Fatalf("mirror state = %s, want failing", v.State)
	}
	h.Remote.AllowAll()
	c2 := h.Commit("a.txt", "2")
	h.Push("feature/bad", c2, false)
	h.Relay(p)
	h.waitTip("feature/bad", c2)
	h.waitRef(p, "feature/bad", func(r wardtest.RefView) bool { return r.State == "synced" && r.Failure == "" && r.Attempts == 0 })

	h.Remote.Pass.Set("rotated")
	c3 := h.Commit("a.txt", "3")
	h.Push("feature/a", c3, false)
	h.Relay(p)
	h.waitRef(p, "feature/a", func(r wardtest.RefView) bool { return r.Failure == "remote_auth" })
	h.WriteFile("remote.cred", "rotated\n")
	c4 := h.Commit("a.txt", "4")
	h.Push("feature/a", c4, false)
	h.Relay(p)
	h.waitTip("feature/a", c4)

	h.Remote.Srv.Close()
	h.Push("feature/c", h.Commit("a.txt", "5"), false)
	h.Relay(p)
	h.waitRef(p, "feature/c", func(r wardtest.RefView) bool { return r.Failure == "remote_unreachable" })
}

func TestMirrorNeverTouchesRefsThatNoPatternMatchesAnyMore(t *testing.T) {
	h := newHarness(t)
	clk := wardtest.NewFakeClock(func() { h.Note("timer", "") })
	h.Remote.RejectRef("refs/heads/feature/a")
	p := h.StartWard(wardtest.Opts{Clock: clk})
	h.Skip()
	c1 := h.Commit("a.txt", "1")
	h.Push("feature/a", c1, false)
	h.Relay(p)
	h.waitRef(p, "feature/a", func(r wardtest.RefView) bool { return r.Failure == "remote_rejected" })
	p.Stop()

	h.Remote.AllowAll()
	p = h.StartWard(wardtest.Opts{Refs: []string{"feature/keep"}, Clock: clk})
	clk.Advance(time.Minute)
	h.waitRef(p, "feature/a", func(r wardtest.RefView) bool { return r.State == "synced" })
	if got := h.Remote.Tip("refs/heads/feature/a"); got != "" {
		t.Fatalf("an excluded ref was pushed to %s", got)
	}

	orphan := h.Remote.Orphan()
	h.Remote.SetRef("refs/heads/feature/a", orphan)
	h.DeleteRef("feature/a")
	n := h.Count("reconcile")
	p.Do("POST", "/v1/mirrors/"+wardtest.MirrorName+"/reconcile", h.Token(token.ScopeOperator, ""), nil, nil)
	h.WaitFor("reconcile", func() bool { return h.Count("reconcile") > n })
	h.Push("feature/keep", c1, false)
	h.Relay(p)
	h.waitTip("feature/keep", c1)
	if got := h.Remote.Tip("refs/heads/feature/a"); got != orphan {
		t.Fatalf("an excluded ref changed to %q", got)
	}
}

func TestMirrorRunsAnotherReconcileWhenOneIsRequestedDuringAPass(t *testing.T) {
	h := newHarness(t)
	h.Http = true
	p := h.StartWard(wardtest.Opts{})
	op := h.Token(token.ScopeOperator, "")
	n := h.Count("reconcile")
	entered, release := h.Remote.Hold()
	p.Do("POST", "/v1/mirrors/"+wardtest.MirrorName+"/reconcile", op, nil, nil)
	select {
	case <-entered:
	case <-time.After(20 * time.Second): //lint:allow wallclock a wait on another process that no bubble holds
		t.Fatal("the first pass never listed the remote")
	}
	p.Do("POST", "/v1/mirrors/"+wardtest.MirrorName+"/reconcile", op, nil, nil)
	release()
	h.WaitFor("two passes", func() bool { return h.Count("reconcile") >= n+2 })
}

func TestMirrorCatchesUpAfterASequenceGap(t *testing.T) {
	h := newHarness(t)
	a, b := sameRefPartition(h.Repo)
	p := h.StartWard(wardtest.Opts{Refs: []string{a, b}})
	h.Skip()
	c1 := h.Commit("a.txt", "1")
	h.Push(a, c1, false)
	h.Relay(p)
	h.waitTip(a, c1)

	c2 := h.Commit("a.txt", "2")
	h.Push(b, c2, false)
	h.Skip()
	c3 := h.Commit("a.txt", "3")
	h.Push(a, c3, false)
	h.Relay(p)
	h.waitTip(b, c2)
	h.waitTip(a, c3)
	if got := p.Metric(`ward_hook_events_total{result="gap"}`); got != 1 {
		t.Fatalf("gap events = %v, want 1", got)
	}
}

func TestMirrorCatchesUpAtStartAfterDowntime(t *testing.T) {
	h := newHarness(t)
	p := h.StartWard(wardtest.Opts{})
	h.Skip()
	c1 := h.Commit("a.txt", "1")
	h.Push("feature/a", c1, false)
	h.Relay(p)
	h.waitTip("feature/a", c1)
	p.Stop()

	c2 := h.Commit("a.txt", "2")
	h.Push("feature/a", c2, false)
	h.Push("feature/b", c2, false)
	h.StartWard(wardtest.Opts{})
	h.waitTip("feature/a", c2)
	h.waitTip("feature/b", c2)
}

func TestMirrorResetsAfterMotteLosesTheEvents(t *testing.T) {
	h := newHarness(t)
	p := h.StartWard(wardtest.Opts{})
	h.Skip()
	before, err := h.OperatorClient().Subscriptions(t.Context())
	if err != nil || len(before) != 1 {
		t.Fatalf("subscriptions = %v, %v", before, err)
	}
	p.Stop()

	c1 := h.Commit("a.txt", "1")
	h.Push("feature/r", c1, false)
	h.Motte.PruneEvents(t, time.Now().Add(time.Hour))
	resets := h.Count("reset")
	p = h.StartWard(wardtest.Opts{})
	h.waitTip("feature/r", c1)
	h.WaitFor("reset", func() bool { return h.Count("reset") > resets })
	after, err := h.OperatorClient().Subscriptions(t.Context())
	if err != nil || len(after) != 1 || after[0].ID == before[0].ID {
		t.Fatalf("subscriptions after reset = %v, %v (before %v)", after, err, before)
	}
	h.Cursor = after[0].Cursor
	c2 := h.Commit("a.txt", "2")
	h.Push("feature/r", c2, false)
	h.Relay(p)
	h.waitTip("feature/r", c2)
}

func TestMirrorHandlesARemoteMovedOutsideWard(t *testing.T) {
	h := newHarness(t)
	p := h.StartWard(wardtest.Opts{})
	h.Skip()
	c1 := h.Commit("a.txt", "1")
	h.Push("feature/a", c1, false)
	h.Relay(p)
	h.waitTip("feature/a", c1)

	h.Remote.SetRef("refs/heads/feature/a", h.Remote.Orphan())
	c2 := h.Commit("a.txt", "2")
	h.Push("feature/a", c2, false)
	h.Relay(p)
	h.waitTip("feature/a", c2)
	h.waitRef(p, "feature/a", func(r wardtest.RefView) bool { return r.State == "synced" && r.Failure == "" })
	if got := p.Metric(`ward_mirror_pushes_total{mirror="m1",result="stale"}`); got != 1 {
		t.Fatalf("stale pushes = %v, want 1", got)
	}

	h.Remote.SetRef("refs/heads/feature/b", h.Remote.Orphan())
	h.Push("feature/b", c2, false)
	h.Relay(p)
	h.waitTip("feature/b", c2)
}

func TestMirrorBacksOffOnTheInjectedClockAndTakesNewsAtOnce(t *testing.T) {
	h := newHarness(t)
	h.Remote.RejectRef("refs/heads/feature/bad")
	clk := wardtest.NewFakeClock(func() { h.Note("timer", "") })
	p := h.StartWard(wardtest.Opts{Clock: clk})
	h.Skip()
	h.Push("feature/bad", h.Commit("a.txt", "1"), false)
	h.Relay(p)
	h.waitRef(p, "feature/bad", func(r wardtest.RefView) bool { return r.Attempts == 1 })
	h.WaitFor("a retry timer", func() bool { return clk.Pending() >= 1 })

	clk.Advance(500 * time.Millisecond)
	if r, _ := p.Status().Ref("feature/bad"); r.Attempts != 1 {
		t.Fatalf("attempts = %d before the backoff ends", r.Attempts)
	}
	clk.Advance(1500 * time.Millisecond)
	h.waitRef(p, "feature/bad", func(r wardtest.RefView) bool { return r.Attempts == 2 })
	h.WaitFor("a second retry timer", func() bool { return clk.Pending() >= 1 })

	h.Remote.AllowAll()
	c2 := h.Commit("a.txt", "2")
	h.Push("feature/bad", c2, false)
	h.Relay(p)
	h.waitTip("feature/bad", c2)
	h.waitRef(p, "feature/bad", func(r wardtest.RefView) bool { return r.State == "synced" })
}

func TestMirrorPrunesUnknownRemoteRefsOnlyWhenAsked(t *testing.T) {
	t.Parallel()
	for _, prune := range []bool{false, true} {
		t.Run(fmt.Sprint("prune_unknown=", prune), func(t *testing.T) {
			h := newHarness(t)
			stray := h.Remote.Orphan()
			h.Remote.SetRef("refs/heads/feature/stray", stray)
			h.Remote.SetRef("refs/heads/other/keep", stray)
			p := h.StartWard(wardtest.Opts{Prune: prune})
			h.Skip()
			c1 := h.Commit("a.txt", "1")
			h.Push("feature/a", c1, false)
			h.Relay(p)
			h.waitTip("feature/a", c1)
			want := stray
			if prune {
				want = ""
			}
			h.waitTip("feature/stray", want)
			if got := h.Remote.Tip("refs/heads/other/keep"); got != stray {
				t.Fatalf("an unmatched remote ref changed to %q", got)
			}
		})
	}
}

func TestMirrorDeletesIdleAndOverBudgetClonesAndFetchesAgain(t *testing.T) {
	t.Parallel()
	for name, o := range map[string]wardtest.Opts{"idle ttl": {Ttl: "1ns"}, "disk budget": {Budget: "1"}} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			p := h.StartWard(o)
			h.Skip()
			dirs := func() []string { d, _ := filepath.Glob(filepath.Join(h.DataDir, "clones", "*")); return d }
			for i := range 2 {
				n := h.Count("batch")
				c := h.Commit("a.txt", fmt.Sprint(i))
				h.Push("feature/a", c, false)
				h.Relay(p)
				h.WaitFor("the batch", func() bool { return h.Count("batch") > n && h.Remote.Tip("refs/heads/feature/a") == c })
				if got := dirs(); len(got) != 0 {
					t.Fatalf("clones left after batch %d: %v", i, got)
				}
			}
		})
	}
}

func TestServiceAnswersWithTheErrorEnvelopeAndChecksTokens(t *testing.T) {
	h := newHarness(t)
	p := h.StartWard(wardtest.Opts{})
	op, read := h.Token(token.ScopeOperator, ""), h.Token(token.ScopeRead, h.Repo)
	other := h.Token(token.ScopeRead, "native:other")
	land := h.Token(token.ScopeLand, h.Repo)
	path := "/v1/mirrors/" + wardtest.MirrorName
	tests := []struct {
		name, method, path, tok string
		want                    int
		code                    string
	}{
		{"health needs no token", "GET", "/health", "", 200, ""},
		{"ready needs no token", "GET", "/ready", "", 200, ""},
		{"metrics needs no token", "GET", "/metrics", "", 200, ""},
		{"unknown path", "GET", "/nope", "", 404, "not_found"},
		{"wrong method", "DELETE", "/v1/mirrors", op, 405, "method_not_allowed"},
		{"no token", "GET", "/v1/mirrors", "", 401, "unauthorized"},
		{"garbage token", "GET", "/v1/mirrors", "wd1.x.y", 401, "unauthorized"},
		{"list as operator", "GET", "/v1/mirrors", op, 200, ""},
		{"list as read", "GET", "/v1/mirrors", read, 403, "forbidden"},
		{"get as operator", "GET", path, op, 200, ""},
		{"get own repo as read", "GET", path, read, 200, ""},
		{"get other repo as read", "GET", path, other, 403, "forbidden"},
		{"get as land", "GET", path, land, 403, "forbidden"},
		{"get unknown as read", "GET", "/v1/mirrors/zzz", read, 403, "forbidden"},
		{"get unknown as operator", "GET", "/v1/mirrors/zzz", op, 404, "not_found"},
		{"bad cursor", "GET", path + "?cursor=!!", op, 400, "invalid_body"},
		{"reconcile as read", "POST", path + "/reconcile", read, 403, "forbidden"},
		{"reconcile unknown", "POST", "/v1/mirrors/zzz/reconcile", op, 404, "not_found"},
		{"reset as read", "POST", "/v1/hooks/motte/reset", read, 403, "forbidden"},
		{"reset as operator", "POST", "/v1/hooks/motte/reset", op, 202, ""},
	}
	for _, tt := range tests {
		code, body := p.Do(tt.method, tt.path, tt.tok, nil, nil)
		var env struct {
			Error struct {
				Code    string
				Message string
				Details any
			}
		}
		_ = json.Unmarshal(body, &env)
		if code != tt.want || (tt.code != "" && env.Error.Code != tt.code) {
			t.Errorf("%s: %d %s, want %d %s", tt.name, code, body, tt.want, tt.code)
		}
	}
	expired, _ := token.Signer{Kid: "c", Key: h.CallerSK}.Mint(token.Claims{Scope: token.ScopeOperator, Exp: time.Now().Add(-time.Minute).Unix()})
	_, a := p.Do("GET", "/v1/mirrors", "", nil, nil)
	_, b := p.Do("GET", "/v1/mirrors", expired, nil, nil)
	if string(a) != string(b) || strings.Contains(string(b), expired) {
		t.Errorf("rejections differ: %s vs %s", a, b)
	}
	h.WaitFor("the reset", func() bool { return h.Count("reset") > 0 })
}

func TestServiceSaysWhyItRefusesATokenThatLivesTooLong(t *testing.T) {
	h := newHarness(t)
	p := h.StartWard(wardtest.Opts{})
	long := func(scope token.Scope, repo string) string {
		tok, err := token.Signer{Kid: "c", Key: h.CallerSK}.Mint(token.Claims{Scope: scope, Repo: repo, Exp: time.Now().Add(time.Hour).Unix()})
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	for i, c := range []struct{ method, path, tok string }{
		{"GET", "/v1/mirrors", long(token.ScopeOperator, "")},
		{"POST", "/v1/runner/leases", long(token.ScopeRunner, "")},
		{"POST", "/v1/results", long(token.ScopeCheck, h.Repo)},
		{"GET", "/v1/lands?repo=" + h.Repo, long(token.ScopeOperator, "")},
	} {
		if code, body := p.Do(c.method, c.path, c.tok, []byte(`{}`), nil); code != http.StatusUnauthorized || !strings.Contains(string(body), "more than 15 minutes ahead") {
			t.Errorf("%s %s: %d %s, want 401 and the limit", c.method, c.path, code, body)
		}
		if _, body := p.Do("GET", "/metrics", "", nil, nil); !strings.Contains(string(body), fmt.Sprintf("ward_tokens_refused_total{reason=\"life\"} %d\n", i+1)) {
			t.Errorf("%s %s: the metric did not count the refusal", c.method, c.path)
		}
	}
	if code, body := p.Do("GET", "/v1/mirrors/"+wardtest.MirrorName, long(token.ScopeRead, h.Repo), nil, nil); code != http.StatusOK {
		t.Errorf("a read token of an hour: %d %s", code, body)
	}
}

func TestServiceAcceptsWD1TokensOnlyWhileTheCutoverIsOpen(t *testing.T) {
	h := newHarness(t)
	old := wardtest.MustGenerate(t)
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"kid":"old","scope":"operator","exp":` + strconv.FormatInt(time.Now().Add(10*time.Minute).Unix(), 10) + `}`))
	sig, err := old.Sign("ward-token-v1", []byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	wd1 := "wd1." + payload + "." + base64.RawURLEncoding.EncodeToString(sig)
	legacy := `[{"kid":"old","key":"` + old.Public().String() + `","scopes":["operator"]}]`
	for accept, want := range map[string]int{"1": 200, "0": 401} {
		p := h.StartWard(wardtest.Opts{Env: map[string]string{"WARD_TRUSTED_KEYS_WD1": legacy, "WARD_ACCEPT_WD1": accept}})
		if code, body := p.Do("GET", "/v1/mirrors", wd1, nil, nil); code != want {
			t.Errorf("WARD_ACCEPT_WD1=%s: %d %s, want %d", accept, code, body, want)
		}
		p.Stop()
	}
}

func TestConfigRefusesWhatTheSpecificationRefuses(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cred := write("cred", "x")
	sk := wardtest.MustGenerate(t)
	seed := write("seed", wardtest.PemOf(t, sk))
	short := write("k", "AAAA")
	base := map[string]string{"WARD_DATA_DIR": dir, "WARD_MOTTE_URL": "http://m", "WARD_MOTTE_KID": "k", "WARD_MOTTE_KEY_FILE": seed, "WARD_LISTEN": "127.0.0.1:0"}
	mirrors := `[{"name":"a","repo":"native:r","remote":"https://h/r","refs":["main"],"credential_file":"` + cred + `"}]`
	for name, c := range map[string]struct {
		extra map[string]string
		want  string
	}{
		"missing data dir":      {map[string]string{"WARD_DATA_DIR": ""}, "WARD_DATA_DIR"},
		"short key":             {map[string]string{"WARD_MOTTE_KEY_FILE": short}, "WARD_MOTTE_KEY_FILE"},
		"unknown trusted scope": {map[string]string{"WARD_TRUSTED_KEYS": `[{"kid":"c","key":"` + sk.Public().String() + `","scopes":["merge"]}]`}, "merge"},
		"unknown event source":  {map[string]string{"WARD_MIRROR_EVENTS": "webhook"}, "WARD_MIRROR_EVENTS"},
		"mirror without url":    {map[string]string{"WARD_MIRRORS": mirrors}, "WARD_PUBLIC_URL"},
		"short hook secret":     {map[string]string{"WARD_MIRRORS": mirrors, "WARD_PUBLIC_URL": "http://w", "WARD_HOOK_SECRET_FILE": write("s", "short")}, "WARD_HOOK_SECRET_FILE"},
		"bad budget":            {map[string]string{"WARD_CLONE_DISK_BUDGET": "-1"}, "WARD_CLONE_DISK_BUDGET"},
		"bad ttl":               {map[string]string{"WARD_CLONE_IDLE_TTL": "soon"}, "WARD_CLONE_IDLE_TTL"},
		"oidc without issuer":   {map[string]string{"WARD_OIDC_AUDIENCE": "a"}, "WARD_OIDC"},
		"oidc bad algorithm":    {map[string]string{"WARD_OIDC_ISSUER": "https://i", "WARD_OIDC_AUDIENCE": "a", "WARD_OIDC_ALGS": "HS256", "WARD_OIDC_RULES": `[{"principals":["a@b"],"repos":["native:r"]}]`}, "HS256"},
		"oidc any subject":      {map[string]string{"WARD_OIDC_ISSUER": "https://i", "WARD_OIDC_AUDIENCE": "a", "WARD_OIDC_CLAIM": "sub", "WARD_OIDC_RULES": `[{"principals":["*"],"repos":["native:r"]}]`}, "WARD_OIDC_REPO_CLAIM"},
		"oidc rule with scope":  {map[string]string{"WARD_OIDC_ISSUER": "https://i", "WARD_OIDC_AUDIENCE": "a", "WARD_OIDC_RULES": `[{"principals":["a@b"],"repos":["native:r"],"scope":"operator"}]`}, "scope"},
		"audience over http":    {map[string]string{"WARD_AUDIENCE": "http://ward.example.test"}, "WARD_AUDIENCE"},
		"home over http":        {map[string]string{"WARD_HOMES": `{"east":{"url":"http://ward.example.test","kid":"sk_1","key_file":"` + seed + `"}}`}, "east: url"},
		"home with a wrong kid": {map[string]string{"WARD_HOMES": `{"east":{"url":"https://ward.example.test","kid":"sk_1","key_file":"` + seed + `"}}`}, signing.KeyID("sk_", sk.Public())},
		"home with a new field": {map[string]string{"WARD_HOMES": `{"east":{"url":"https://ward.example.test","waive":true}}`}, "WARD_HOMES"},
		"tls without key":       {map[string]string{"WARD_TLS_CERT": "c.pem"}, "WARD_TLS"},
	} {
		env := map[string]string{}
		for k, v := range base {
			env[k] = v
		}
		for k, v := range c.extra {
			env[k] = v
		}
		err := serve.Run(t.Context(), func(k string) string { return env[k] }, nil, mirror.Options{}, nil, nil)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want a refusal that names %q", name, err, c.want)
		}
	}
}

func TestMirrorResolvesRelativePaths(t *testing.T) {
	h := newHarness(t)
	p := h.StartWard(wardtest.Opts{Relative: true})
	h.Skip()
	c1 := h.Commit("a.txt", "1")
	h.Push("feature/a", c1, false)
	h.Relay(p)
	h.waitTip("feature/a", c1)
}

func TestMirrorKeepsAReconcileRequestMadeBeforeStartFinishes(t *testing.T) {
	h := newHarness(t)
	p := h.StartWard(wardtest.Opts{})
	p.Stop()
	entered, release := h.HoldMotte()
	n := h.Count("reconcile")
	p = h.StartWard(wardtest.Opts{Proxied: true, NoWait: true})
	select {
	case <-entered:
	case <-time.After(20 * time.Second): //lint:allow wallclock a wait on another process that no bubble holds
		t.Fatal("ward never asked motte for its subscriptions")
	}
	if code, _ := p.Do("POST", "/v1/mirrors/"+wardtest.MirrorName+"/reconcile", h.Token(token.ScopeOperator, ""), nil, nil); code != http.StatusAccepted {
		t.Fatalf("reconcile answered %d", code)
	}
	release()
	h.WaitFor("the reconcile", func() bool { return h.Count("reconcile") > n })
}

func TestMirrorDeletesClonesOfMirrorsThatAreNoLongerConfigured(t *testing.T) {
	h := newHarness(t)
	stray := filepath.Join(h.DataDir, "clones", "0123456789abcdef.git")
	wardtest.Git(t, h.DataDir, "init", "--bare", "-q", stray)
	p := h.StartWard(wardtest.Opts{})
	h.Skip()
	c1 := h.Commit("a.txt", "1")
	h.Push("feature/a", c1, false)
	h.Relay(p)
	h.WaitFor("the batch", func() bool { return h.Count("batch") > 0 && h.Remote.Tip("refs/heads/feature/a") == c1 })
	if _, err := os.Stat(stray); err == nil {
		t.Fatal("the clone of an unconfigured repository is still there")
	}
}

func TestMirrorChangesFromTheSubscriptionToPollingAndBackWithoutALostChange(t *testing.T) {
	t.Parallel()
	h := &harness{wardtest.NewDelivering(t)}
	h.Remote.LogPushes()
	change := func(content string) string {
		c := h.Commit("a.txt", content)
		h.Push("feature/a", c, false)
		return c
	}
	p := h.StartWard(wardtest.Opts{})
	c1 := change("1")
	h.waitTip("feature/a", c1)
	p.Stop()
	c2 := change("2")
	clock := wardtest.NewFakeClock(func() { h.Note("timer", "") })
	p = h.StartWard(wardtest.Opts{Clock: clock, Proxied: true, Env: map[string]string{
		"WARD_MIRROR_EVENTS": "poll", "WARD_PUBLIC_URL": "", "WARD_HOOK_SECRET_FILE": ""}})
	arrives := func(commit string) {
		h.WaitFor("the read of "+commit, func() bool {
			clock.Advance(12 * time.Second)
			return h.Remote.Tip("refs/heads/feature/a") == commit
		})
	}
	arrives(c2)
	c3 := change("3")
	arrives(c3)
	if subs, err := h.OperatorClient().Subscriptions(t.Context()); err != nil || len(subs) != 1 {
		t.Fatalf("subscriptions = %v, %v; want the one of the earlier time", subs, err)
	}
	if code, _ := p.Do("POST", "/v1/hooks/motte", "", []byte("{}"), nil); code != http.StatusNotFound {
		t.Errorf("the receiver answered %d while ward polls", code)
	}
	reconciles := h.Count("reconcile")
	if code, _ := p.Do("POST", "/v1/mirrors/reset", h.Token(token.ScopeOperator, ""), nil, nil); code != http.StatusAccepted {
		t.Errorf("reset answered %d", code)
	}
	h.WaitFor("the reconcile of the reset", func() bool {
		clock.Advance(12 * time.Second)
		return h.Count("reconcile") > reconciles
	})
	p.Stop()
	for _, g := range h.Grants {
		if g.Claims(t).Scope == grant.ScopeOperator {
			t.Errorf("%s %s used an operator grant while ward polls", g.Method, g.Path)
		}
	}

	c4 := change("4")
	h.StartWard(wardtest.Opts{})
	h.waitTip("feature/a", c4)
	c5 := change("5")
	h.waitTip("feature/a", c5)
	for i, c := range []string{c1, c2, c3, c4, c5} {
		if n := strings.Count(h.Remote.PushLog(), " "+c+" "); n != 1 {
			t.Errorf("change %d was pushed %d times", i+1, n)
		}
	}
}

func TestTheOnlyMirrorGetsBackADeletedRefWhenItReturns(t *testing.T) {
	h := newHarness(t)
	c := h.Commit("a.txt", "1")
	h.Push("feature/a", c, false)
	p := h.StartWard(wardtest.Opts{})
	h.waitTip("feature/a", c)
	p.Stop()
	p = h.StartWard(wardtest.Opts{NoMirror: true})
	if code, _ := p.Do("GET", "/health", "", nil, nil); code != http.StatusOK {
		t.Fatalf("ward without a mirror answered %d", code)
	}
	p.Stop()
	h.Remote.DeleteRef("refs/heads/feature/a")
	h.StartWard(wardtest.Opts{})
	h.waitTip("feature/a", c)
}
