package runner

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/majorcontext/motte/client"
	"github.com/majorcontext/ward/runnerdiff"
	"github.com/majorcontext/ward/runnerproto"
)

const diffTreeBulk = 10000

func (m MotteFetcher) Diff(ctx context.Context, req runnerproto.Request, grant GrantFunc, lim runnerdiff.Limits) ([]byte, error) {
	return runnerdiff.Diff(ctx, motteSource{client.New(m.URL, grant)}, req.BaseTree, req.Tree, lim)
}

type motteSource struct{ c *client.Client }

var _ runnerdiff.Source = motteSource{}

func (s motteSource) Trees(ctx context.Context, sha string) (map[string][]runnerdiff.Entry, error) {
	out, err := s.c.Trees(ctx, sha, diffTreeBulk)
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

func (s motteSource) Blobs(ctx context.Context, shas []string) ([][]byte, error) {
	out := make([][]byte, 0, len(shas))
	for len(shas) > 0 {
		n := min(len(shas), blobBatchMax)
		got, err := s.c.Blobs(ctx, shas[:n])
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
