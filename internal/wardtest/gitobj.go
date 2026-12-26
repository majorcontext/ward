package wardtest

import (
	"bytes"
	"compress/zlib"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"go.majorcontext.com/motte/api"
	"go.majorcontext.com/motte/client"
)

type GitObj struct {
	Kind string
	Data []byte
	Id   string
	raw  [sha1.Size]byte
}

func NewObj(kind string, data []byte) GitObj {
	sum := sha1.Sum(append(fmt.Appendf(nil, "%s %d\x00", kind, len(data)), data...))
	return GitObj{Kind: kind, Data: data, Id: fmt.Sprintf("%x", sum), raw: sum}
}

// TreeObjs returns the objects of files and the tree that holds them. A name with a slash is a file in a directory, and content with the prefix "symlink:" is a symbolic link.
func TreeObjs(files map[string]string) ([]GitObj, GitObj) {
	type entry struct{ sort, mode, name, raw string }
	dirs := map[string]map[string]string{}
	var entries []entry
	var objs []GitObj
	for n, content := range files {
		if dir, rest, ok := strings.Cut(n, "/"); ok {
			if dirs[dir] == nil {
				dirs[dir] = map[string]string{}
			}
			dirs[dir][rest] = content
			continue
		}
		mode := "100644"
		if commit, ok := strings.CutPrefix(content, "submodule:"); ok {
			raw, _ := hex.DecodeString(commit)
			entries = append(entries, entry{n, "160000", n, string(raw)})
			continue
		}
		if target, ok := strings.CutPrefix(content, "symlink:"); ok {
			mode, content = "120000", target
		} else if body, ok := strings.CutPrefix(content, "exec:"); ok {
			mode, content = "100755", body
		}
		b := NewObj("blob", []byte(content))
		objs = append(objs, b)
		entries = append(entries, entry{n, mode, n, string(b.raw[:])})
	}
	for dir, sub := range dirs {
		more, t := TreeObjs(sub)
		objs = append(objs, more...)
		entries = append(entries, entry{dir + "/", "40000", dir, string(t.raw[:])})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].sort < entries[j].sort })
	var tree bytes.Buffer
	for _, e := range entries {
		fmt.Fprintf(&tree, "%s %s\x00%s", e.mode, e.name, e.raw)
	}
	t := NewObj("tree", tree.Bytes())
	return append(objs, t), t
}

// CommitObjs returns the blobs, the trees and the commit of files on top of parent. An empty parent makes a root commit.
func CommitObjs(files map[string]string, parent, msg string, when int64) []GitObj {
	objs, t := TreeObjs(files)
	var c strings.Builder
	fmt.Fprintf(&c, "tree %s\n", t.Id)
	if parent != "" {
		fmt.Fprintf(&c, "parent %s\n", parent)
	}
	fmt.Fprintf(&c, "author a <a@example.com> %[1]d +0000\ncommitter a <a@example.com> %[1]d +0000\n\n%s\n", when, msg)
	return append(objs, NewObj("commit", []byte(c.String())))
}

func WriteLoose(dir string, objs []GitObj) error {
	for _, o := range objs {
		p := filepath.Join(dir, "objects", o.Id[:2], o.Id[2:])
		if _, err := os.Stat(p); err == nil {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		var z bytes.Buffer
		w, _ := zlib.NewWriterLevel(&z, zlib.NoCompression)
		_, _ = fmt.Fprintf(w, "%s %d\x00", o.Kind, len(o.Data))
		_, _ = w.Write(o.Data)
		_ = w.Close()
		if err := os.WriteFile(p, z.Bytes(), 0o444); err != nil {
			return err
		}
	}
	return nil
}

func WriteRef(dir, ref, id string) error {
	p := filepath.Join(dir, ref)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(id+"\n"), 0o644)
}

// history holds the commits that a test makes without a working clone: the objects go to motte over HTTP.
type history struct {
	Node   *client.Client
	tip    string
	n      int64
	Files  map[string]map[string]string
	Parent map[string]string
}

func (h *Harness) writer() *client.Client {
	if h.Hist.Node == nil {
		ws := "w" + strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(h.RepoPath))
		ctx := h.T.Context()
		if _, err := h.OperatorClient().Claim(ctx, ws, api.ClaimRequest{Epoch: 1, Owner: "o1", Repo: h.Repo}); err != nil {
			h.T.Fatal(err)
		}
		h.Hist.Node = h.Motte.Client(h.Motte.NodeGrant(h.T, ws, 1, h.Repo))
		h.Hist.Files, h.Hist.Parent = map[string]map[string]string{}, map[string]string{}
	}
	return h.Hist.Node
}

// CommitOn uploads a commit of files on top of parent. The commit of a test with no parent is a root commit.
func (h *Harness) CommitOn(parent string, files map[string]string, msg string) string {
	h.T.Helper()
	h.writer()
	h.Hist.n++
	objs := CommitObjs(files, parent, msg, 1700000000+h.Hist.n)
	put := make([]client.Object, len(objs))
	for i, o := range objs {
		put[i] = client.Object{Type: o.Kind, Data: o.Data}
	}
	if _, err := h.Hist.Node.PutObjects(h.T.Context(), put); err != nil {
		h.T.Fatal(err)
	}
	id := objs[len(objs)-1].Id
	h.Hist.Files[id], h.Hist.Parent[id] = files, parent
	return id
}

// ChainOn uploads n commits of files, one on the other, on top of parent in one call, and returns the last.
func (h *Harness) ChainOn(parent string, files map[string]string, n int) string {
	h.T.Helper()
	h.writer()
	var put []client.Object
	for range n {
		h.Hist.n++
		objs := CommitObjs(files, parent, "step", 1700000000+h.Hist.n)
		for _, o := range objs {
			put = append(put, client.Object{Type: o.Kind, Data: o.Data})
		}
		id := objs[len(objs)-1].Id
		h.Hist.Files[id], h.Hist.Parent[id] = files, parent
		parent = id
	}
	if _, err := h.Hist.Node.PutObjects(h.T.Context(), put); err != nil {
		h.T.Fatal(err)
	}
	return parent
}

// With returns the files of commit and one more.
func (h *Harness) With(commit, file, content string) map[string]string {
	files := map[string]string{file: content}
	for k, v := range h.Hist.Files[commit] {
		if k != file {
			files[k] = v
		}
	}
	return files
}

// Commit adds a commit on the last commit of the history and returns it.
func (h *Harness) Commit(file, content string) string {
	h.T.Helper()
	h.writer()
	h.Hist.tip = h.CommitOn(h.Hist.tip, h.With(h.Hist.tip, file, content), "edit "+file)
	return h.Hist.tip
}

// Amend replaces the last commit of the history with one of another message.
func (h *Harness) Amend(msg string) string {
	h.T.Helper()
	h.Hist.tip = h.CommitOn(h.Hist.Parent[h.Hist.tip], h.Hist.Files[h.Hist.tip], msg)
	return h.Hist.tip
}

// swap points a ref of motte at a commit of the history. The ref moves by any step, as a force push does.
func (h *Harness) swap(ref, commit string) {
	h.T.Helper()
	mc := h.MergeClient()
	var gen int64
	if cur, err := mc.Ref(h.T.Context(), ref); err == nil {
		gen = cur.Generation
	}
	if _, err := mc.SwapRef(h.T.Context(), ref, gen, commit); err != nil {
		h.T.Fatal(err)
	}
}
