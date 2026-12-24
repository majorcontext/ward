package view

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/idxfile"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/storage/memory"
	"go.majorcontext.com/motte/client"
	"go.majorcontext.com/ward/internal/check"
)

const (
	dirMode  = "40000"
	hasBatch = 4096
)

type Builder struct {
	Reader, Importer *client.Client
	trees            map[string][]entry
	made             map[string]plumbing.EncodedObject
}

// Make gives the commit no parent and a fixed text, so equal views have one commit. motte holds the objects only after Store.
func (b *Builder) Make(ctx context.Context, tree string, inputs []string) (viewTree, commit string, err error) {
	if viewTree, _, err = b.filter(ctx, tree, "", inputs); err != nil {
		return "", "", err
	}
	const who = "ward <ward@ward.invalid> 0 +0000"
	return viewTree, b.add(plumbing.CommitObject, fmt.Appendf(nil, "tree %s\nauthor %s\ncommitter %s\n\nview of a check\n", viewTree, who, who)), nil
}

func (b *Builder) filter(ctx context.Context, sha, prefix string, inputs []string) (id string, empty bool, err error) {
	entries, err := b.read(ctx, sha)
	if err != nil {
		return "", false, err
	}
	var out []byte
	for _, e := range entries {
		inside, above := check.MatchInputs(inputs, prefix+e.name)
		switch {
		case inside:
		case above && e.mode == dirMode:
			sub, none, err := b.filter(ctx, hex.EncodeToString(e.id), prefix+e.name+"/", inputs)
			if err != nil {
				return "", false, err
			}
			if none {
				continue
			}
			h := plumbing.NewHash(sub)
			e.id = h[:]
		default:
			continue
		}
		out = append(fmt.Appendf(out, "%s %s\x00", e.mode, e.name), e.id...)
	}
	return b.add(plumbing.TreeObject, out), len(out) == 0, nil
}

func (b *Builder) Directories(ctx context.Context, tree string) ([]string, error) {
	entries, err := b.read(ctx, tree)
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, e := range entries {
		if e.mode == dirMode {
			dirs = append(dirs, e.name)
		}
	}
	return dirs, nil
}

func (b *Builder) read(ctx context.Context, sha string) ([]entry, error) {
	if es, ok := b.trees[sha]; ok {
		return es, nil
	}
	obj, err := b.Reader.Object(ctx, sha)
	if err != nil {
		return nil, err
	}
	if obj.Type != "tree" {
		return nil, fmt.Errorf("view: %s is a %s, not a tree", sha, obj.Type)
	}
	es, err := parse(obj.Data)
	if err != nil {
		return nil, fmt.Errorf("the tree %s is %w", sha, err)
	}
	if b.trees == nil {
		b.trees = map[string][]entry{}
	}
	b.trees[sha] = es
	return es, nil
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
