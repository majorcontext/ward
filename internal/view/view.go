package view

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/idxfile"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/storage/memory"
	"go.majorcontext.com/motte/client"
)

const (
	dirMode  = "40000"
	hasBatch = 4096
	// maxEntries and maxBytes bound the memory of a Builder, which keeps each tree that it reads.
	maxEntries = 1_000_000
	maxBytes   = 64 << 20
)

// ErrTooLarge means that the views of one round need more than maxEntries tree entries or maxBytes of trees.
var ErrTooLarge = fmt.Errorf("the inputs of the checks need more than %d tree entries or %d bytes of trees", maxEntries, maxBytes)

// Builder makes the views of one round of lands.
type Builder struct {
	Reader, Importer *client.Client
	trees            map[string]*tree
	entries, bytes   int
	made             map[string]plumbing.EncodedObject
}

type tree struct {
	entries []entry
	at      map[string]int
}

// wanted is a part of the paths of the inputs. A part that ends an input is whole, and what is below it does not matter.
type wanted struct {
	whole bool
	below map[string]*wanted
}

func want(inputs []string) *wanted {
	top := &wanted{below: map[string]*wanted{}}
	for _, in := range inputs {
		w := top
		for part := range strings.SplitSeq(in, "/") {
			next := w.below[part]
			if next == nil {
				next = &wanted{below: map[string]*wanted{}}
				w.below[part] = next
			}
			w = next
		}
		w.whole = true
	}
	return top
}

// Make gives the commit no parent and a fixed text, so equal views have one commit. motte holds the objects only after Store.
func (b *Builder) Make(ctx context.Context, tree string, inputs []string) (viewTree, commit string, err error) {
	if viewTree, _, err = b.filter(ctx, tree, want(inputs)); err != nil {
		return "", "", err
	}
	const who = "ward <ward@ward.invalid> 0 +0000"
	return viewTree, b.add(plumbing.CommitObject, fmt.Appendf(nil, "tree %s\nauthor %s\ncommitter %s\n\nview of a check\n", viewTree, who, who)), nil
}

// filter follows the inputs and not the entries, because many paths can name one large tree.
func (b *Builder) filter(ctx context.Context, sha string, w *wanted) (id string, empty bool, err error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	t, err := b.read(ctx, sha)
	if err != nil {
		return "", false, err
	}
	var found []int
	for name := range w.below {
		if i, ok := t.at[name]; ok {
			found = append(found, i)
		}
	}
	slices.Sort(found)
	var out []byte
	for _, i := range found {
		e := t.entries[i]
		if below := w.below[e.name]; !below.whole {
			if e.mode != dirMode {
				continue
			}
			sub, none, err := b.filter(ctx, hex.EncodeToString(e.id), below)
			if err != nil {
				return "", false, err
			}
			if none {
				continue
			}
			h := plumbing.NewHash(sub)
			e.id = h[:]
		}
		out = append(fmt.Appendf(out, "%s %s\x00", e.mode, e.name), e.id...)
	}
	return b.add(plumbing.TreeObject, out), len(out) == 0, nil
}

// Entry gives the mode and the ID of the entry at path, or of the first parent of path that is no directory: what a
// checkout shows below a link or a submodule is not in the tree. The answer starts with the path of that entry, so a
// parent never compares equal to the path below it. It gives "" when the tree has neither.
func (b *Builder) Entry(ctx context.Context, tree, path string) (string, error) {
	parts := strings.Split(path, "/")
	for i, name := range parts {
		t, err := b.read(ctx, tree)
		if err != nil {
			return "", err
		}
		at, ok := t.at[name]
		if !ok {
			return "", nil
		}
		e := t.entries[at]
		if i == len(parts)-1 || e.mode != dirMode {
			return strings.Join(parts[:i+1], "/") + " " + e.mode + " " + hex.EncodeToString(e.id), nil
		}
		tree = hex.EncodeToString(e.id)
	}
	return "", nil
}

// Unseen gives the first path that differs between the trees from and to and that seen does not cover. seen says whether
// a path is inside what a check reads, and whether a part of what a check reads is below it; dir says that the path is a
// directory in each tree that has it. Unseen reads only the trees above such a part, so its cost is the one of the
// views. An empty ID is a tree with no entry.
func (b *Builder) Unseen(ctx context.Context, from, to, prefix string, seen func(path string, dir bool) (inside, above bool)) (string, error) {
	sides := [2]*tree{{}, {}}
	for i, id := range [2]string{from, to} {
		if id != "" {
			t, err := b.read(ctx, id)
			if err != nil {
				return "", err
			}
			sides[i] = t
			if prefix != "" && len(t.entries) == 0 {
				return strings.TrimSuffix(prefix, "/"), nil
			}
		}
	}
	for n, e := range slices.Concat(sides[0].entries, sides[1].entries) {
		if _, twice := sides[0].at[e.name]; twice && n >= len(sides[0].entries) {
			continue
		}
		var modes, ids [2]string
		for i, t := range sides {
			if at, ok := t.at[e.name]; ok {
				modes[i], ids[i] = t.entries[at].mode, hex.EncodeToString(t.entries[at].id)
			}
		}
		p, dir := prefix+e.name, (modes[0] == "" || modes[0] == dirMode) && (modes[1] == "" || modes[1] == dirMode)
		inside, above := seen(p, dir)
		switch {
		case modes[0] == modes[1] && ids[0] == ids[1] || inside:
			continue
		case !dir || !above:
			return p, nil
		}
		if p, err := b.Unseen(ctx, ids[0], ids[1], p+"/", seen); p != "" || err != nil {
			return p, err
		}
	}
	return "", nil
}

func (b *Builder) Directories(ctx context.Context, tree string) ([]string, error) {
	t, err := b.read(ctx, tree)
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, e := range t.entries {
		if e.mode == dirMode {
			dirs = append(dirs, e.name)
		}
	}
	return dirs, nil
}

func (b *Builder) read(ctx context.Context, sha string) (*tree, error) {
	if t, ok := b.trees[sha]; ok {
		return t, nil
	}
	obj, err := b.Reader.Object(ctx, sha)
	if err != nil {
		return nil, err
	}
	if obj.Type != "tree" {
		return nil, fmt.Errorf("view: %s is a %s, not a tree", sha, obj.Type)
	}
	if b.bytes += len(obj.Data); b.bytes > maxBytes {
		return nil, ErrTooLarge
	}
	es, err := parse(obj.Data)
	if err != nil {
		return nil, fmt.Errorf("the tree %s is %w", sha, err)
	}
	if b.entries += len(es); b.entries > maxEntries {
		return nil, ErrTooLarge
	}
	return b.keep(sha, es), nil
}

func (b *Builder) keep(sha string, es []entry) *tree {
	t := &tree{es, make(map[string]int, len(es))}
	for i, e := range es {
		t.at[e.name] = i
	}
	if b.trees == nil {
		b.trees = map[string]*tree{}
	}
	b.trees[sha] = t
	return t
}

func (b *Builder) add(t plumbing.ObjectType, data []byte) string {
	o := &plumbing.MemoryObject{}
	o.SetType(t)
	_, _ = o.Write(data)
	if b.made == nil {
		b.made = map[string]plumbing.EncodedObject{}
	}
	id := o.Hash().String()
	b.made[id] = o
	return id
}

func (b *Builder) Store(ctx context.Context) error {
	st := memory.NewStorage()
	var missing []plumbing.Hash
	for shas := range slices.Chunk(slices.Sorted(maps.Keys(b.made)), hasBatch) {
		has, err := b.Reader.Has(ctx, shas)
		if err != nil {
			return err
		}
		if len(has) != len(shas) {
			return fmt.Errorf("view: motte answered %d of %d objects", len(has), len(shas))
		}
		for i, sha := range shas {
			if has[i] {
				continue
			}
			h, err := st.SetEncodedObject(b.made[sha])
			if err != nil {
				return err
			}
			missing = append(missing, h)
		}
	}
	if len(missing) == 0 {
		b.made = nil
		return nil
	}
	var pack, index bytes.Buffer
	if _, err := packfile.NewEncoder(&pack, st, false).Encode(missing, 0); err != nil {
		return err
	}
	w := new(idxfile.Writer)
	p, err := packfile.NewParser(packfile.NewScanner(bytes.NewReader(pack.Bytes())), w)
	if err != nil {
		return err
	}
	if _, err := p.Parse(); err != nil {
		return err
	}
	idx, err := w.Index()
	if err != nil {
		return err
	}
	if _, err := idxfile.NewEncoder(&index).Encode(idx); err != nil {
		return err
	}
	if err := b.Importer.ImportPack(ctx, fmt.Sprintf("%x", sha256.Sum256(pack.Bytes())), index.Bytes(), pack.Bytes()); err != nil {
		return err
	}
	b.made = nil
	return nil
}
