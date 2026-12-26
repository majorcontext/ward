package serve_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"go.majorcontext.com/ward/internal/wardtest"
)

func TestMirrorPushesWithAnInstallationTokenAndRefreshesItWhenItExpires(t *testing.T) {
	h := newHarness(t)
	clk := wardtest.NewFakeClock(func() { h.Note("timer", "") })
	gh := wardtest.NewFakeGitHub(t, h.Remote, clk)
	p := h.StartWard(wardtest.Opts{Clock: clk, App: gh})
	h.Skip()

	c1 := h.Commit("a.txt", "1")
	h.Push("feature/a", c1, false)
	h.Relay(p)
	h.waitTip("feature/a", c1)
	if n := gh.Issued(); n != 1 {
		t.Fatalf("tokens issued = %d for the reconcile and a push inside the token life, want 1", n)
	}

	clk.Advance(56 * time.Minute)
	c2 := h.Commit("a.txt", "2")
	h.Push("feature/a", c2, false)
	h.Relay(p)
	h.waitTip("feature/a", c2)
	if n := gh.Issued(); n != 2 {
		t.Fatalf("tokens issued = %d after the first token neared its expiry, want 2", n)
	}
}

func TestMirrorShowsRefusedTokenExchangeAsRemoteAuthAndRecovers(t *testing.T) {
	h := newHarness(t)
	clk := wardtest.NewFakeClock(func() { h.Note("timer", "") })
	gh := wardtest.NewFakeGitHub(t, h.Remote, clk)
	p := h.StartWard(wardtest.Opts{Clock: clk, App: gh})
	h.Skip()

	gh.Refuse(http.StatusUnauthorized)
	clk.Advance(56 * time.Minute)
	c1 := h.Commit("a.txt", "1")
	h.Push("feature/a", c1, false)
	h.Relay(p)
	h.waitRef(p, "feature/a", func(r wardtest.RefView) bool {
		return r.State == "failing" && r.Failure == "remote_auth" && !strings.Contains(r.Message, "ghs_")
	})

	gh.Refuse(0)
	h.WaitFor("a retry timer", func() bool { return clk.Pending() >= 1 })
	clk.Advance(10 * time.Minute)
	h.waitTip("feature/a", c1)
}
