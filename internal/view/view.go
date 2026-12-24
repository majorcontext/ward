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
	"go.majorcontext.com/ward/internal/check"
)

const (
	dirMode  = "40000"
	hasBatch = 4096
)

type Builder struct {
	Reader, Importer *client.Client
	trees            map[string][]byte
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
	raw, err := b.read(ctx, sha)
	if err != nil {
		return "", false, err
	}
	var out []byte
	for len(raw) > 0 {
		head, rest, ok := bytes.Cut(raw, []byte{0})
		mode, name, named := strings.Cut(string(head), " ")
		if !ok || !named || len(rest) < len(plumbing.Hash{}) {
			return "", false, fmt.Errorf("view: tree %s is malformed", sha)
		}
		entry := rest[:len(plumbing.Hash{})]
		raw = rest[len(entry):]
		inside, above := check.MatchInputs(inputs, prefix+name)
		switch {
		case inside:
		case above && mode == dirMode:
			sub, none, err := b.filter(ctx, hex.EncodeToString(entry), prefix+name+"/", inputs)
			if err != nil {
				return "", false, err
			}
			if none {
				continue
			}
			h := plumbing.NewHash(sub)
			entry = h[:]
		default:
			continue
		}
		out = append(append(append(out, head...), 0), entry...)
	}
	return b.add(plumbing.TreeObject, out), len(out) == 0, nil
}

func (b *Builder) read(ctx context.Context, sha string) ([]byte, error) {
	if raw, ok := b.trees[sha]; ok {
		return raw, nil
	}
	obj, err := b.Reader.Object(ctx, sha)
	if err != nil {
		return nil, err
	}
	if obj.Type != "tree" {
		return nil, fmt.Errorf("view: %s is a %s, not a tree", sha, obj.Type)
	}
	if b.trees == nil {
		b.trees = map[string][]byte{}
	}
	b.trees[sha] = obj.Data
	return obj.Data, nil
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
	return b.Importer.ImportPack(ctx, fmt.Sprintf("%x", sha256.Sum256(pack.Bytes())), index.Bytes(), pack.Bytes())
}
