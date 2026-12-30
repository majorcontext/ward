package view

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
	"go.majorcontext.com/motte/api"
	"go.majorcontext.com/motte/client"
)

func raw(entries ...string) []byte {
	var b bytes.Buffer
	for _, e := range entries {
		head, id, _ := strings.Cut(e, "=")
		h := plumbing.ComputeHash(plumbing.BlobObject, []byte(id))
		if len(id) == 40 {
			h = plumbing.NewHash(id)
		}
		b.WriteString(head + "\x00" + string(h[:]))
	}
	return b.Bytes()
}

// serve gives a Builder on a motte that holds the trees, and the ID of each tree.
func serve(t *testing.T, trees ...[]byte) (*Builder, []string) {
	t.Helper()
	held, ids := map[string][]byte{}, make([]string, len(trees))
	for i, data := range trees {
		ids[i] = plumbing.ComputeHash(plumbing.TreeObject, data).String()
		held[ids[i]] = data
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(api.Object{Type: "tree", Data: base64.StdEncoding.EncodeToString(held[path.Base(r.URL.Path)])})
	}))
	t.Cleanup(srv.Close)
	return &Builder{Reader: client.New(srv.URL, func(context.Context) (string, error) { return "g", nil })}, ids
}

func id(data []byte) string { return plumbing.ComputeHash(plumbing.TreeObject, data).String() }

func TestMakeKeepsTheInputsAtTheirPaths(t *testing.T) {
	t.Parallel()
	b := raw("100644 x=x")
	a := raw("40000 b="+id(b), "100644 c=c")
	b2, ids := serve(t, raw("40000 a="+id(a), "100644 f=f", "120000 link=a", "40000 z="+id(a)), a, b)
	for inputs, want := range map[string][]byte{
		"a a/b f":           raw("40000 a="+id(a), "100644 f=f"),
		"a/b z/c":           raw("40000 a="+id(raw("40000 b="+id(b))), "40000 z="+id(raw("100644 c=c"))),
		"link/b f/x a/none": {},
		"a/b/x a/c link":    raw("40000 a="+id(a), "120000 link=a"),
	} {
		if got, _, err := b2.Make(t.Context(), ids[0], strings.Fields(inputs)); err != nil || got != id(want) {
			t.Errorf("%s: view %s, %v, want %s", inputs, got, err, id(want))
		}
	}
}

func TestMakeFollowsManyInputsThroughOneLargeTree(t *testing.T) {
	t.Parallel()
	const n = 3000
	files, dirs, inputs := make([]string, n), make([]string, n), make([]string, n)
	for i := range n {
		files[i] = fmt.Sprintf("100644 f%05d=f", i)
	}
	shared := id(raw(files...))
	for i := range n {
		dirs[i], inputs[i] = fmt.Sprintf("40000 d%05d=%s", i, shared), fmt.Sprintf("d%05d/none", i)
	}
	b, ids := serve(t, raw(dirs...), raw(files...))
	if got, _, err := b.Make(t.Context(), ids[0], inputs); err != nil || got != id(nil) {
		t.Fatalf("view %s, %v, want the empty tree", got, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := b.Make(ctx, ids[0], inputs); !errors.Is(err, context.Canceled) {
		t.Errorf("a view after the end of the context: %v", err)
	}
	for _, held := range []Builder{{entries: maxEntries}, {bytes: maxBytes}} {
		b.trees, b.entries, b.bytes = nil, held.entries, held.bytes
		if _, _, err := b.Make(t.Context(), ids[0], inputs); !errors.Is(err, ErrTooLarge) {
			t.Errorf("a view with %d entries and %d bytes: %v", held.entries, held.bytes, err)
		}
	}
}

func TestEntryTellsAFileFromALinkAndFindsAPathBelowADirectory(t *testing.T) {
	t.Parallel()
	sub := raw("100644 f=x")
	b, ids := serve(t, raw("100644 a=x", "40000 d="+id(sub)), raw("120000 a=x"), sub, raw("100644 d=x"))
	got := map[string]string{}
	for name, at := range map[string][2]string{"file": {ids[0], "a"}, "link": {ids[1], "a"}, "below": {ids[0], "d/f"}, "absent": {ids[0], "a/f/g"}, "parent": {ids[3], "d/f"}, "none": {ids[1], "d"}} {
		e, err := b.Entry(t.Context(), at[0], at[1])
		if got[name] = e; err != nil {
			t.Fatal(err)
		}
	}
	if got["file"] == got["link"] || got["below"] == got["parent"] || got["absent"] != got["file"] || got["none"] != "" || !strings.HasPrefix(got["link"], "a 120000 ") || !strings.HasPrefix(got["below"], "d/f 100644 ") {
		t.Errorf("entries = %v", got)
	}
}

func TestUnseenNamesADirectoryWithoutAnEntryAboveAnInput(t *testing.T) {
	t.Parallel()
	b, ids := serve(t, raw("100644 a=x"), raw("100644 a=x", "40000 d="+id(nil)), nil)
	p, err := b.Unseen(t.Context(), ids[0], ids[1], "", func(string, bool) (bool, bool) { return false, true })
	if err != nil || p != "d" {
		t.Errorf("unseen = %q, %v, want d", p, err)
	}
}
