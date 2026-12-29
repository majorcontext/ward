// Package runnerdiff makes the diff that a runner gives a check in WARD_DIFF_FILE (see Standalone runner, Diff, in
// docs/architecture.md). A runner gives it the trees and blobs of its store through Source, and writes ErrorText of a
// failure to WARD_DIFF_ERROR.
package runnerdiff

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	fdiff "github.com/go-git/go-git/v5/plumbing/format/diff"
	"github.com/go-git/go-git/v5/utils/diff"
	"github.com/sergi/go-diff/diffmatchpatch"
)

const (
	binaryProbe   = 8000
	dirMode       = "40000"
	submoduleMode = "160000"
	entryCost     = 256
	quantum       = time.Millisecond
	// maxPathBytes bounds the paths of the records of ID.
	maxPathBytes = 64 << 20
	// maxHeld bounds the memory of the trees that a walk holds, also of those that a read of the source adds and the walk does
	// not visit. An entry counts heldCost and its name.
	maxHeld  = 128 << 20
	heldCost = 64
)

var (
	ErrTooLarge = errors.New("diff too large")
	ErrNoBase   = errors.New("the request has no base")
)

// Default holds the bounds of ward runner. A zero field of the Limits of a call takes its value from Default.
var Default = Limits{Bytes: 16 << 20, Entries: 1_000_000, LineTime: time.Minute}

// Limits bounds one diff. Bytes bounds the blobs that the diff reads and the diff itself, Entries the tree entries that it
// reads, and LineTime the line diff of all files; a file whose line diff runs out of time gets a coarser diff that still
// applies.
type Limits struct {
	Bytes    int64
	Entries  int
	LineTime time.Duration
}

// Entry is an entry of a git tree. Name holds the raw bytes of the name. Mode is the git mode in octal without leading
// zeros, such as "100644", "40000" or "160000". Size is the size of the blob, and 0 for a tree or a submodule.
type Entry struct {
	Name, Mode, SHA string
	Size            int64
}

// Source reads the git objects of one repository. Trees returns the entries of the tree sha and may return more trees
// of the same read, keyed by their SHA. Blobs returns the content of each blob in the order of shas.
type Source interface {
	Trees(ctx context.Context, sha string) (map[string][]Entry, error)
	Blobs(ctx context.Context, shas []string) ([][]byte, error)
}

// ErrorText is the value of WARD_DIFF_ERROR for a failure of Diff.
func ErrorText(err error) string {
	switch {
	case errors.Is(err, ErrTooLarge):
		return ErrTooLarge.Error()
	case errors.Is(err, ErrNoBase):
		return ErrNoBase.Error()
	}
	return "diff failed: " + err.Error()
}

type side struct {
	path, mode, sha string
	size            int64
}

type change struct{ from, to *side }

// Diff returns the git unified diff from baseTree to tree. An empty baseTree gives ErrNoBase, and a diff over a bound
// gives ErrTooLarge.
func Diff(ctx context.Context, src Source, baseTree, tree string, lim Limits) ([]byte, error) {
	if baseTree == "" {
		return nil, ErrNoBase
	}
	lim = Limits{cmp.Or(lim.Bytes, Default.Bytes), cmp.Or(lim.Entries, Default.Entries), cmp.Or(lim.LineTime, Default.LineTime)}
	d := differ{src: src, trees: map[string][]Entry{}, budget: lim.Bytes, maxVisited: lim.Entries}
	if err := d.compare(ctx, baseTree, tree, ""); err != nil {
		return nil, err
	}
	var shas []string
	seen := map[string]bool{}
	for _, ch := range d.changes {
		for _, s := range []*side{ch.from, ch.to} {
			if s == nil || s.mode == submoduleMode {
				continue
			}
			if d.budget -= s.size; d.budget < 0 {
				return nil, ErrTooLarge
			}
			if !seen[s.sha] {
				seen[s.sha] = true
				shas = append(shas, s.sha)
			}
		}
	}
	blobs := map[string][]byte{}
	if len(shas) > 0 {
		got, err := src.Blobs(ctx, shas)
		if err != nil {
			return nil, err
		}
		if len(got) != len(shas) {
			return nil, fmt.Errorf("the source returned %d blobs for %d", len(got), len(shas))
		}
		for i, b := range got {
			blobs[shas[i]] = b
		}
	}
	end := time.Now().Add(lim.LineTime)
	out := &capped{max: d.budget}
	enc := fdiff.NewUnifiedEncoder(out, fdiff.DefaultContextLines)
	for _, ch := range d.changes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := enc.Encode(patch{[]fdiff.FilePatch{newFilePatch(ch, blobs, max(time.Until(end), quantum))}}); err != nil {
			return nil, err
		}
	}
	return out.buf.Bytes(), nil
}

type differ struct {
	src        Source
	trees      map[string][]Entry
	changes    []change
	budget     int64
	held       int
	visited    int
	maxVisited int
}

type capped struct {
	buf bytes.Buffer
	max int64
}

func (c *capped) Write(p []byte) (int, error) {
	if int64(c.buf.Len()+len(p)) > c.max {
		return 0, ErrTooLarge
	}
	return c.buf.Write(p)
}

func needsQuoting(path string) bool {
	return strings.ContainsFunc(path, func(r rune) bool { return r < 0x20 || r == 0x7f || r == '"' || r == '\\' })
}

func (d *differ) tree(ctx context.Context, sha string) ([]Entry, error) {
	if sha == "" {
		return nil, nil
	}
	if t, ok := d.trees[sha]; ok {
		return t, nil
	}
	out, err := d.src.Trees(ctx, sha)
	if err != nil {
		return nil, err
	}
	for s, es := range out {
		if _, ok := d.trees[s]; ok {
			continue
		}
		for _, e := range es {
			d.held += heldCost + len(e.Name)
		}
		if d.held > maxHeld {
			return nil, ErrTooLarge
		}
		d.trees[s] = es
	}
	t, ok := d.trees[sha]
	if !ok {
		return nil, fmt.Errorf("the source did not return tree %s", sha)
	}
	return t, nil
}

func (d *differ) compare(ctx context.Context, from, to, prefix string) error {
	if from == to {
		return nil
	}
	a, err := d.tree(ctx, from)
	if err != nil {
		return err
	}
	b, err := d.tree(ctx, to)
	if err != nil {
		return err
	}
	if d.visited += len(a) + len(b); d.visited > d.maxVisited {
		return ErrTooLarge
	}
	type item struct {
		key, name string
		a, b      *Entry
	}
	key := func(e *Entry) string {
		if e.Mode == dirMode {
			return e.Name + "/"
		}
		return e.Name
	}
	byKey := map[string]*item{}
	for i, side := range [][]Entry{a, b} {
		for j := range side {
			e := &side[j]
			it := byKey[key(e)]
			if it == nil {
				it = &item{key: key(e), name: e.Name}
				byKey[it.key] = it
			}
			if i == 0 {
				it.a = e
			} else {
				it.b = e
			}
		}
	}
	charged := map[string]bool{}
	items := slices.SortedFunc(maps.Values(byKey), func(x, y *item) int { return strings.Compare(x.key, y.key) })
	for _, it := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := it.name
		var ea, eb Entry
		inA, inB := it.a != nil, it.b != nil
		if inA {
			ea = *it.a
		}
		if inB {
			eb = *it.b
		}
		if inA && inB && ea.SHA == eb.SHA && ea.Mode == eb.Mode {
			continue
		}
		if !charged[n] {
			charged[n] = true
			if d.budget -= entryCost + 2*int64(len(prefix)+len(n)); d.budget < 0 {
				return ErrTooLarge
			}
		}
		path := prefix + n
		if needsQuoting(path) {
			return fmt.Errorf("path %q needs quoting, which the diff does not do", path)
		}
		var subFrom, subTo string
		var from, to *side
		if inA {
			if ea.Mode == dirMode {
				subFrom = ea.SHA
			} else {
				from = &side{path, ea.Mode, ea.SHA, ea.Size}
			}
		}
		if inB {
			if eb.Mode == dirMode {
				subTo = eb.SHA
			} else {
				to = &side{path, eb.Mode, eb.SHA, eb.Size}
			}
		}
		switch {
		case from != nil && to != nil && fileType(from.mode) != fileType(to.mode):
			d.changes = append(d.changes, change{from, nil}, change{nil, to})
		case from != nil || to != nil:
			d.changes = append(d.changes, change{from, to})
		}
		if subFrom != "" || subTo != "" {
			if err := d.compare(ctx, subFrom, subTo, path+"/"); err != nil {
				return err
			}
		}
	}
	return nil
}

type patch struct{ files []fdiff.FilePatch }

func (p patch) FilePatches() []fdiff.FilePatch { return p.files }
func (patch) Message() string                  { return "" }

type file struct{ s *side }

func (f file) Hash() plumbing.Hash { return plumbing.NewHash(f.s.sha) }
func (f file) Mode() filemode.FileMode {
	m, _ := filemode.New(f.s.mode)
	return m
}
func (f file) Path() string { return f.s.path }

type chunk struct {
	text string
	op   fdiff.Operation
}

func (c chunk) Content() string       { return c.text }
func (c chunk) Type() fdiff.Operation { return c.op }

type filePatch struct {
	from, to fdiff.File
	binary   bool
	chunks   []fdiff.Chunk
}

func (p filePatch) IsBinary() bool               { return p.binary }
func (p filePatch) Files() (from, to fdiff.File) { return p.from, p.to }
func (p filePatch) Chunks() []fdiff.Chunk        { return p.chunks }

func newFilePatch(ch change, blobs map[string][]byte, budget time.Duration) filePatch {
	var p filePatch
	var old, cur []byte
	if ch.from != nil {
		p.from, old = file{ch.from}, blobs[ch.from.sha]
	}
	if ch.to != nil {
		p.to, cur = file{ch.to}, blobs[ch.to.sha]
	}
	if isBinary(old) || isBinary(cur) || ch.from != nil && ch.from.mode == submoduleMode || ch.to != nil && ch.to.mode == submoduleMode {
		p.binary = true
		return p
	}
	ops := map[diffmatchpatch.Operation]fdiff.Operation{diffmatchpatch.DiffEqual: fdiff.Equal, diffmatchpatch.DiffInsert: fdiff.Add, diffmatchpatch.DiffDelete: fdiff.Delete}
	for _, d := range diff.DoWithTimeout(string(old), string(cur), budget) {
		p.chunks = append(p.chunks, chunk{d.Text, ops[d.Type]})
	}
	return p
}

func fileType(mode string) string { return mode[:min(len(mode), 3)] }

func isBinary(b []byte) bool { return bytes.IndexByte(b[:min(len(b), binaryProbe)], 0) >= 0 }

// ID returns the diff ID of the change from baseTree to tree. It gives ErrTooLarge when it would visit more than maxEntries
// entries, when the paths of the entries that differ have more than 64 MiB in all, or when the trees that src gives have more than
// 128 MiB, where an entry counts 64 bytes and its name.
func ID(ctx context.Context, src Source, baseTree, tree string, maxEntries int) (string, error) {
	if baseTree == "" {
		return "", ErrNoBase
	}
	w := idWalk{differ: differ{src: src, trees: map[string][]Entry{}, budget: maxPathBytes, maxVisited: cmp.Or(maxEntries, Default.Entries)}}
	if err := w.compare(ctx, baseTree, tree, ""); err != nil {
		return "", err
	}
	slices.SortFunc(w.records, func(a, b record) int { return strings.Compare(a.path, b.path) })
	h := sha256.New()
	for _, r := range w.records {
		h.Write([]byte(r.text))
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type record struct{ path, text string }

type idWalk struct {
	differ
	records []record
}

const zeroObject = "0000000000000000000000000000000000000000"

func (w *idWalk) add(path string, from, to *Entry) {
	side := func(e *Entry) string {
		if e == nil {
			return "0 " + zeroObject
		}
		return e.Mode + " " + e.SHA
	}
	w.records = append(w.records, record{path, path + "\x00" + side(from) + " " + side(to) + "\n"})
}

func (w *idWalk) compare(ctx context.Context, from, to, prefix string) error {
	if from == to {
		return nil
	}
	a, err := w.tree(ctx, from)
	if err != nil {
		return err
	}
	b, err := w.tree(ctx, to)
	if err != nil {
		return err
	}
	if w.visited += len(a) + len(b); w.visited > w.maxVisited {
		return ErrTooLarge
	}
	am, bm := map[string]*Entry{}, map[string]*Entry{}
	for i := range a {
		am[a[i].Name] = &a[i]
	}
	for i := range b {
		bm[b[i].Name] = &b[i]
	}
	names := slices.Collect(maps.Keys(am))
	for n := range bm {
		if am[n] == nil {
			names = append(names, n)
		}
	}
	for _, n := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		ea, eb := am[n], bm[n]
		if ea != nil && eb != nil && ea.Mode == eb.Mode && ea.SHA == eb.SHA {
			continue
		}
		if w.budget -= int64(len(prefix) + len(n)); w.budget < 0 {
			return ErrTooLarge
		}
		var subFrom, subTo string
		var fileFrom, fileTo *Entry
		if ea != nil && ea.Mode == dirMode {
			subFrom = ea.SHA
		} else {
			fileFrom = ea
		}
		if eb != nil && eb.Mode == dirMode {
			subTo = eb.SHA
		} else {
			fileTo = eb
		}
		if (fileFrom != nil || fileTo != nil) && (fileFrom == nil || fileTo == nil || fileFrom.Mode != fileTo.Mode || fileFrom.SHA != fileTo.SHA) {
			w.add(prefix+n, fileFrom, fileTo)
		}
		if subFrom != subTo {
			if err := w.compare(ctx, subFrom, subTo, prefix+n+"/"); err != nil {
				return err
			}
		}
	}
	return nil
}
