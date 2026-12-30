package land_test

import (
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"go.majorcontext.com/motte/signing"

	"go.majorcontext.com/ward/internal/check"
	"go.majorcontext.com/ward/internal/dispatch/pull"
	"go.majorcontext.com/ward/internal/land"
	"go.majorcontext.com/ward/internal/state/memory"
	"go.majorcontext.com/ward/internal/wardtest"
	"go.majorcontext.com/ward/internal/workflow/local"
	"go.majorcontext.com/ward/runnerproto"
)

func TestAChangeOutsideTheInputsOfEveryCheckFailsAloneInATrainAndAfterARestart(t *testing.T) {
	t.Parallel()
	h, st := wardtest.NewLand(t), memory.New()
	file := func(more, unchecked string) string {
		return `{"checks":[{"name":"t","inputs":["app","docs/api",".ward"],"run":["true"]}` + more + `],"unchecked":["docs"` + unchecked + `]}`
	}
	base := map[string]string{".ward/checks.json": file("", ""), "app/a": "1", "docs/d": "1"}
	with := func(path, content string) map[string]string {
		out := maps.Clone(base)
		out[path] = content
		return out
	}
	files := map[string]map[string]string{"kind": with("docs", "a file"), "whole": with(".ward/checks.json", file(`,{"name":"new","run":["true"]}`, "")), "adds": with(".ward/checks.json", file("", `,"free"`)), "dir": with("free/x", "1"), "app": with("app/a", "2"),
		"fails": with(".ward/checks.json", file(`,{"name":"new","inputs":["app"],"run":["false"]}`, `,"free"`))}
	delete(files["kind"], "docs/d")
	files["whole"]["README"] = "a check without inputs that the change brings reads it"
	tree := func(fs map[string]string) string { _, root := wardtest.TreeObjs(fs); return root.Id }
	push := func(ref, parent string, fs map[string]string) (c string) {
		c = h.CommitOn(parent, fs, ref)
		h.Push(ref, c, false)
		return c
	}
	tip := h.CommitOn("", base, "base")
	for _, ref := range []string{"main", "resumed", "train", "drop", "moved"} {
		h.Push(ref, tip, false)
	}
	heads := map[string]string{}
	for name, fs := range files {
		heads[name] = push(name, tip, fs)
	}
	own := map[string]string{".ward/checks.json": strings.Replace(file("", `,".ward"`), `,".ward"]`, "]", 1), "app/a": "1"}
	heads["own"] = push("own", "", own)
	push("first-file", push("none", "", map[string]string{"app/a": "1"}), map[string]string{"app/a": "1", ".ward/checks.json": file("", "")})
	for name, more := range map[string]string{"own-reader": `,{"name":"new","inputs":[".ward"],"run":["true"]}`, "own-wide": `,{"name":"new","run":["true"]}`} {
		push(name, heads["own"], map[string]string{".ward/checks.json": strings.Replace(own[".ward/checks.json"], `"run":["true"]}`, `"run":["true"]}`+more, 1), "app/a": "1"})
	}
	root := h.CommitOn("", with("README", "new"), "root")
	push("moved", tip, with("README", "new"))
	heads["back"] = push("back", root, files["app"])
	parsed, _ := check.Parse([]byte(base[".ward/checks.json"]))
	stored := []land.Land{{ID: "land-adds", Ref: "train", Branch: "adds", State: land.Queued}, {ID: "land-below", Ref: "train", Branch: "dir", State: land.Queued},
		{ID: "land-kind", Ref: "main", Branch: "kind", State: land.Queued}, {ID: "land-own", Ref: "own", Branch: "own-reader", State: land.Queued}, {ID: "land-wide", Ref: "own", Branch: "own-wide", State: land.Queued}, {ID: "land-whole", Ref: "main", Branch: "whole", State: land.Queued}, {ID: "land-first", Ref: "none", Branch: "first-file", State: land.Queued},
		{ID: "land-fails", Ref: "drop", Branch: "fails", State: land.Queued}, {ID: "land-alone", Ref: "drop", Branch: "dir", State: land.Queued},
		{ID: "land-back", Ref: "moved", Branch: "back", Base: root, State: land.Checking, Trial: &land.Trial{Head: heads["back"], Base: root, Tree: tree(files["app"]), Tip: heads["app"], From: tip, FromTree: tree(base), Checks: parsed.Checks}},
		{ID: "land-resumed", Ref: "resumed", Branch: "kind", State: land.Checking, Trial: &land.Trial{Head: heads["kind"], Base: tip, Tree: tree(files["kind"]), Tip: heads["kind"], From: tip, FromTree: tree(base), Checks: parsed.Checks}}}
	for _, l := range stored {
		l.Repo, l.Checks = h.Repo, make([]land.CheckState, 1)
		if err := st.InsertLand(t.Context(), l, 9); err != nil {
			t.Fatal(err)
		}
	}
	runners := []check.Runner{{Repo: h.Repo, Mode: "pull", Kids: []string{"runner"}, Env: "e"}}
	checks, queue := check.New(st, runners, nil, nil, local.Factory), pull.New(st, runners, nil)
	go func() {
		for {
			l, ok, err := queue.Lease(t.Context(), "runner", runnerproto.IsolationGVisor, time.Minute)
			if err != nil || !ok {
				return
			}
			status := map[string]runnerproto.Status{"true": runnerproto.Pass, "false": runnerproto.Fail}[l.Request.Check.Run[0]]
			_, _, _ = checks.Post(t.Context(), h.Repo, "runner", check.Posted{RequestID: l.Request.RequestID, Status: status})
		}
	}()
	cfg := land.Config{URL: h.Motte.URL, Kid: h.Motte.Operator.Kid, Key: h.Motte.Operator.Key.(*signing.Private), Refs: []string{"*"}}
	s := land.New(cfg, st, checks, nil, nil, local.Factory)
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"land-whole": "", "land-first": "", "land-adds": "", "land-below": "", "land-fails": "check_failed", "land-alone": `"free"`, "land-kind": `touches "docs"`, "land-resumed": `touches "docs"`, "land-own": `touches ".ward"`, "land-wide": `touches ".ward"`, "land-back": `touches "README"`}
	for id, text := range want {
		l, _, err := s.Get(t.Context(), id, time.Minute, "")
		for err == nil && !l.State.Ended() {
			l, _, err = s.Get(t.Context(), id, time.Minute, l.State)
		}
		got := fmt.Sprintf("%+v", l.Error)
		if err != nil || (l.State == land.Landed) != (text == "") || !strings.Contains(got, text) || strings.Contains(text, "docs") && l.Error.Details["path"] != "docs" {
			t.Errorf("land %s = %s %q, %v, want %q", id, l.State, got, err, text)
		}
	}
}
