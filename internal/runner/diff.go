package runner

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	fdiff "github.com/go-git/go-git/v5/plumbing/format/diff"
	"github.com/go-git/go-git/v5/utils/diff"
	"github.com/majorcontext/motte/api"
	"github.com/majorcontext/motte/client"
	"github.com/majorcontext/ward/runnerproto"
	"github.com/sergi/go-diff/diffmatchpatch"
)

const (
	DefaultDiffLimit = 16 << 20
	binaryProbe      = 8000
	dirMode          = "40000"
	diffEntryCost    = 256
	diffTimeBudget   = time.Minute
	diffQuantum      = time.Millisecond
	diffTreeBulk     = 10000
	diffMaxVisited   = defaultMaxFiles
)

var (
	ErrDiffTooLarge = errors.New("diff too large")
	ErrNoBase       = errors.New("the request has no base")
)

type diffSide struct {
	path, mode, sha string
	size            int64
}

type diffChange struct{ from, to *diffSide }

func (m MotteFetcher) Diff(ctx context.Context, req runnerproto.Request, grant GrantFunc, limit int64) ([]byte, error) {
	if req.BaseTree == "" {
		return nil, ErrNoBase
	}
	d := differ{c: client.New(m.URL, grant), trees: map[string][]api.TreeEntry{}, budget: limit}
	if err := d.compare(ctx, req.BaseTree, req.Tree, ""); err != nil {
		return nil, err
	}
	var shas []string
	seen := map[string]bool{}
	for _, ch := range d.changes {
		for _, s := range []*diffSide{ch.from, ch.to} {
			if s == nil || s.mode == "160000" {
				continue
			}
			if d.budget -= s.size; d.budget < 0 {
				return nil, ErrDiffTooLarge
			}
			if !seen[s.sha] {
				seen[s.sha] = true
				shas = append(shas, s.sha)
			}
		}
	}
	blobs := map[string][]byte{}
	for len(shas) > 0 {
		n := min(len(shas), blobBatchMax)
		got, err := d.c.Blobs(ctx, shas[:n])
		if err != nil {
			return nil, err
		}
		if len(got) != n {
			return nil, errors.New("motte returned a different number of blobs")
		}
		for i, b := range got {
			blobs[shas[i]] = b
		}
		shas = shas[n:]
	}
	end := time.Now().Add(diffTimeBudget)
	out := &capped{max: d.budget}
	enc := fdiff.NewUnifiedEncoder(out, fdiff.DefaultContextLines)
	for _, ch := range d.changes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := enc.Encode(patch{[]fdiff.FilePatch{newFilePatch(ch, blobs, max(time.Until(end), diffQuantum))}}); err != nil {
			return nil, err
		}
	}
	return out.buf.Bytes(), nil
}

type differ struct {
	c       *client.Client
	trees   map[string][]api.TreeEntry
	changes []diffChange
	budget  int64
	visited int
}

type capped struct {
	buf bytes.Buffer
	max int64
}

func (c *capped) Write(p []byte) (int, error) {
	if int64(c.buf.Len()+len(p)) > c.max {
		return 0, ErrDiffTooLarge
	}
	return c.buf.Write(p)
}

func needsQuoting(path string) bool {
	return strings.ContainsFunc(path, func(r rune) bool { return r < 0x20 || r == 0x7f || r == '"' || r == '\\' })
}

func (d *differ) tree(ctx context.Context, sha string) ([]api.TreeEntry, error) {
	if sha == "" {
		return nil, nil
	}
	if t, ok := d.trees[sha]; ok {
		return t, nil
	}
	out, err := d.c.Trees(ctx, sha, diffTreeBulk)
	if err != nil {
		return nil, err
	}
	for _, t := range out.Trees {
		d.trees[t.SHA] = t.Entries
	}
	t, ok := d.trees[sha]
	if !ok {
		return nil, fmt.Errorf("motte did not return tree %s", sha)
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
	byName := func(es []api.TreeEntry) (map[string]api.TreeEntry, error) {
		m := map[string]api.TreeEntry{}
		for _, e := range es {
			raw, err := base64.StdEncoding.DecodeString(e.Name)
			if err != nil {
				return nil, fmt.Errorf("tree entry name %q: %w", e.Name, err)
			}
			m[string(raw)] = e
		}
		return m, nil
	}
	if d.visited += len(a) + len(b); d.visited > diffMaxVisited {
		return ErrDiffTooLarge
	}
	am, err := byName(a)
	if err != nil {
		return err
	}
	bm, err := byName(b)
	if err != nil {
		return err
	}
	var names []string
	for n := range am {
		names = append(names, n)
	}
	for n := range bm {
		if _, ok := am[n]; !ok {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	for _, n := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		ea, inA := am[n]
		eb, inB := bm[n]
		if inA && inB && ea.SHA == eb.SHA && ea.Mode == eb.Mode {
			continue
		}
		if d.budget -= diffEntryCost + 2*int64(len(prefix)+len(n)); d.budget < 0 {
			return ErrDiffTooLarge
		}
		path := prefix + n
		if needsQuoting(path) {
			return fmt.Errorf("path %q needs quoting, which the diff does not do", path)
		}
		var subFrom, subTo string
		var from, to *diffSide
		if inA {
			if ea.Mode == dirMode {
				subFrom = ea.SHA
			} else {
				from = &diffSide{path, ea.Mode, ea.SHA, ea.Size}
			}
		}
		if inB {
			if eb.Mode == dirMode {
				subTo = eb.SHA
			} else {
				to = &diffSide{path, eb.Mode, eb.SHA, eb.Size}
			}
		}
		switch {
		case from != nil && to != nil && fileType(from.mode) != fileType(to.mode):
			d.changes = append(d.changes, diffChange{from, nil}, diffChange{nil, to})
		case from != nil || to != nil:
			d.changes = append(d.changes, diffChange{from, to})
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

type diffFile struct{ s *diffSide }

func (f diffFile) Hash() plumbing.Hash { return plumbing.NewHash(f.s.sha) }
func (f diffFile) Mode() filemode.FileMode {
	m, _ := filemode.New(f.s.mode)
	return m
}
func (f diffFile) Path() string { return f.s.path }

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

func newFilePatch(ch diffChange, blobs map[string][]byte, budget time.Duration) filePatch {
	var p filePatch
	var old, cur []byte
	if ch.from != nil {
		p.from, old = diffFile{ch.from}, blobs[ch.from.sha]
	}
	if ch.to != nil {
		p.to, cur = diffFile{ch.to}, blobs[ch.to.sha]
	}
	if isBinary(old) || isBinary(cur) || ch.from != nil && ch.from.mode == "160000" || ch.to != nil && ch.to.mode == "160000" {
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
