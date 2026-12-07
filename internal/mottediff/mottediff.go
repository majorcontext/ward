package mottediff

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/majorcontext/motte/client"
	"github.com/majorcontext/ward/runnerdiff"
)

const (
	treeBulk  = 10000
	blobBatch = 64
)

type Source struct{ C *client.Client }

var _ runnerdiff.Source = Source{}

func (s Source) Trees(ctx context.Context, sha string) (map[string][]runnerdiff.Entry, error) {
	out, err := s.C.Trees(ctx, sha, treeBulk)
	if err != nil {
		return nil, err
	}
	trees := make(map[string][]runnerdiff.Entry, len(out.Trees))
	for _, t := range out.Trees {
		es := make([]runnerdiff.Entry, 0, len(t.Entries))
		for _, e := range t.Entries {
			raw, err := base64.StdEncoding.DecodeString(e.Name)
			if err != nil {
				return nil, fmt.Errorf("tree entry name %q: %w", e.Name, err)
			}
			es = append(es, runnerdiff.Entry{Name: string(raw), Mode: e.Mode, SHA: e.SHA, Size: e.Size})
		}
		trees[t.SHA] = es
	}
	return trees, nil
}

func (s Source) Blobs(ctx context.Context, shas []string) ([][]byte, error) {
	out := make([][]byte, 0, len(shas))
	for len(shas) > 0 {
		n := min(len(shas), blobBatch)
		got, err := s.C.Blobs(ctx, shas[:n])
		if err != nil {
			return nil, err
		}
		if len(got) != n {
			return nil, errors.New("motte returned a different number of blobs")
		}
		out = append(out, got...)
		shas = shas[n:]
	}
	return out, nil
}
