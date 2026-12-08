package runner

import (
	"context"

	"go.majorcontext.com/motte/client"
	"go.majorcontext.com/ward/internal/mottediff"
	"go.majorcontext.com/ward/runnerdiff"
	"go.majorcontext.com/ward/runnerproto"
)

func (m MotteFetcher) Diff(ctx context.Context, req runnerproto.Request, grant GrantFunc, lim runnerdiff.Limits) ([]byte, error) {
	return runnerdiff.Diff(ctx, mottediff.Source{C: client.New(m.URL, grant)}, req.BaseTree, req.Tree, lim)
}
