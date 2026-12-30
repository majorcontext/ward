package land_test

import (
	"os"
	"strings"
	"testing"
	"time"

	"go.majorcontext.com/motte/signing"

	"go.majorcontext.com/ward/internal/check"
	"go.majorcontext.com/ward/internal/land"
	"go.majorcontext.com/ward/internal/state/memory"
	"go.majorcontext.com/ward/internal/wardtest"
	"go.majorcontext.com/ward/internal/workflow/local"
)

func TestMain(m *testing.M) { os.Exit(wardtest.Main(m)) }

func TestOnlyALandWithTheScopeChangesAReservedPathInATrainAfterARestartAndAlone(t *testing.T) {
	t.Parallel()
	h, st := wardtest.NewLand(t), memory.New()
	files := map[string]map[string]string{"base": {"app/a": "1", "ops/rules": "1"}, "other": {"app/a": "2", "ops/rules": "1"}, "edit": {"app/a": "1", "ops/rules": "2"}, "kind": {"app/a": "1", "ops": "a file"}}
	tree := func(name string) string { _, root := wardtest.TreeObjs(files[name]); return root.Id }
	base := h.CommitOn("", files["base"], "base")
	h.Push("main", base, false)
	heads := map[string]string{}
	for _, name := range []string{"other", "edit", "kind"} {
		heads[name] = h.CommitOn(base, files[name], name)
		h.Push(name, heads[name], false)
	}
	h.Push("moved", base, false)
	h.Push("moved", heads["edit"], false)
	root := h.CommitOn("", files["edit"], "root")
	back := h.CommitOn(root, files["other"], "back")
	h.Push("back", back, false)
	stored := []land.Land{{ID: "land-back", Ref: "moved", Branch: "back", Base: root, State: land.Checking, Trial: &land.Trial{Head: back, Base: root, Tree: tree("other"), Tip: heads["other"], From: base, FromTree: tree("base")}},
		{ID: "land-other", Ref: "main", Branch: "other", State: land.Queued}, {ID: "land-edit", Ref: "main", Branch: "edit", State: land.Queued},
		{ID: "land-resumed", Ref: "release", Branch: "edit", State: land.Checking, Trial: &land.Trial{Head: heads["edit"], Base: base, Tree: tree("edit"), Tip: heads["edit"], From: base, FromTree: tree("base")}}}
	for _, l := range stored {
		l.Repo, l.Checks = h.Repo, []land.CheckState{}
		if err := st.InsertLand(t.Context(), l, 9); err != nil {
			t.Fatal(err)
		}
	}
	cfg := land.Config{URL: h.Motte.URL, Kid: h.Motte.Operator.Kid, Key: h.Motte.Operator.Key.(*signing.Private), Refs: []string{"main", "release", "moved"},
		Reserved: []land.Reservation{{Repo: h.Repo, Ref: "*", Paths: []string{"ops"}}}}
	s := land.New(cfg, st, check.New(st, nil, nil, nil, local.Factory), nil, nil, local.Factory)
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, req := range []land.Request{{ID: "land-kind", Branch: "kind"}, {ID: "land-moved", Branch: "kind", Reserved: true, Head: heads["edit"]}, {ID: "land-with-scope", Branch: "edit", Reserved: true, Head: heads["edit"]}} {
		req.Repo, req.Ref = h.Repo, "main"
		if _, err := s.Enqueue(t.Context(), req); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]land.State{"land-back": land.Failed, "land-other": land.Landed, "land-edit": land.Failed, "land-resumed": land.Failed, "land-kind": land.Failed, "land-moved": land.Failed, "land-with-scope": land.Landed}
	for id, state := range want {
		l, _, err := s.Get(t.Context(), id, time.Minute, "")
		for err == nil && !l.State.Ended() {
			l, _, err = s.Get(t.Context(), id, time.Minute, l.State)
		}
		refused := l.Error != nil && l.Error.Code == land.CodeReserved && l.Error.Details["path"] == "ops" && l.Error.Details["scope"] == "land:reserved"
		moved := l.Error != nil && l.Error.Code == land.CodeInvalid && strings.Contains(l.Error.Message, "names the head "+heads["edit"])
		if err != nil || l.State != state || refused != (state == land.Failed && id != "land-moved") || moved != (id == "land-moved") {
			t.Errorf("land %s = %s %+v, %v, want %s", id, l.State, l.Error, err, state)
		}
	}
}
