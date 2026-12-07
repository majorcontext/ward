// Package runnerdifftest is the suite of the diff of a runner. A runner that stores trees its own way runs Run with a
// function that stores files and a function that diffs two stored trees, so its diff matches ward's byte for byte.
package runnerdifftest

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/majorcontext/ward/runnerdiff"
)

// Files maps a path to its content. A content that starts with "symlink:" is a symbolic link to the rest, "exec:" an
// executable file with the rest as content, and "submodule:" a submodule at the commit of the rest.
type Files map[string]string

// Case is one diff from Before to After. A nil Before is a request with no base. Want is the exact diff, or WantErr the
// exact ErrorText of the failure.
type Case struct {
	Name          string
	Before, After Files
	Limits        runnerdiff.Limits
	Want, WantErr string
}

// Run diffs each case of Cases. store stores files and returns the SHA of their git root tree, and diff returns the diff
// between two stored trees.
func Run(t *testing.T, store func(t *testing.T, files Files) string, diff func(ctx context.Context, baseTree, tree string, lim runnerdiff.Limits) ([]byte, error)) {
	for _, c := range Cases {
		t.Run(c.Name, func(t *testing.T) {
			var base string
			if c.Before != nil {
				base = store(t, c.Before)
			}
			got, err := diff(t.Context(), base, store(t, c.After), c.Limits)
			switch {
			case c.WantErr != "" && (err == nil || runnerdiff.ErrorText(err) != c.WantErr):
				t.Fatalf("error = %v, want %q", err, c.WantErr)
			case c.WantErr == "" && err != nil:
				t.Fatal(err)
			case c.WantErr == "" && string(got) != c.Want:
				t.Fatalf("diff:\n%s\nwant:\n%s", got, c.Want)
			}
		})
	}
}

// Mem is a Source in memory. Store gives each tree its git SHA.
type Mem struct {
	mu    sync.Mutex
	trees map[string][]runnerdiff.Entry
	blobs map[string][]byte
}

var _ runnerdiff.Source = (*Mem)(nil)

func NewMem() *Mem {
	return &Mem{trees: map[string][]runnerdiff.Entry{}, blobs: map[string][]byte{}}
}

// Store stores files and returns the SHA of their root tree.
func (m *Mem) Store(files Files) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	root := map[string]any{}
	for p, content := range files {
		dir := root
		parts := strings.Split(p, "/")
		for _, d := range parts[:len(parts)-1] {
			sub, ok := dir[d].(map[string]any)
			if !ok {
				sub = map[string]any{}
				dir[d] = sub
			}
			dir = sub
		}
		dir[parts[len(parts)-1]] = content
	}
	return m.tree(root)
}

func (m *Mem) tree(dir map[string]any) string {
	var es []runnerdiff.Entry
	for name, v := range dir {
		switch v := v.(type) {
		case map[string]any:
			es = append(es, runnerdiff.Entry{Name: name, Mode: "40000", SHA: m.tree(v)})
		case string:
			mode, body := "100644", v
			if rest, ok := strings.CutPrefix(v, "symlink:"); ok {
				mode, body = "120000", rest
			} else if rest, ok := strings.CutPrefix(v, "exec:"); ok {
				mode, body = "100755", rest
			} else if rest, ok := strings.CutPrefix(v, "submodule:"); ok {
				es = append(es, runnerdiff.Entry{Name: name, Mode: "160000", SHA: rest})
				continue
			}
			sha := object("blob", []byte(body))
			m.blobs[sha] = []byte(body)
			es = append(es, runnerdiff.Entry{Name: name, Mode: mode, SHA: sha, Size: int64(len(body))})
		}
	}
	key := func(e runnerdiff.Entry) string {
		if e.Mode == "40000" {
			return e.Name + "/"
		}
		return e.Name
	}
	slices.SortFunc(es, func(a, b runnerdiff.Entry) int { return strings.Compare(key(a), key(b)) })
	var raw bytes.Buffer
	for _, e := range es {
		sum, _ := hex.DecodeString(e.SHA)
		fmt.Fprintf(&raw, "%s %s\x00%s", e.Mode, e.Name, sum)
	}
	sha := object("tree", raw.Bytes())
	m.trees[sha] = es
	return sha
}

func object(kind string, body []byte) string {
	sum := sha1.Sum(append(fmt.Appendf(nil, "%s %d\x00", kind, len(body)), body...))
	return hex.EncodeToString(sum[:])
}

func (m *Mem) Trees(_ context.Context, sha string) (map[string][]runnerdiff.Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	es, ok := m.trees[sha]
	if !ok {
		return nil, fmt.Errorf("no tree %s", sha)
	}
	return map[string][]runnerdiff.Entry{sha: es}, nil
}

func (m *Mem) Blobs(_ context.Context, shas []string) ([][]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([][]byte, len(shas))
	for i, s := range shas {
		b, ok := m.blobs[s]
		if !ok {
			return nil, fmt.Errorf("no blob %s", s)
		}
		out[i] = b
	}
	return out, nil
}
