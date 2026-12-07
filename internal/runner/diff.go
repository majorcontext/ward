package runner

import (
	"context"

	"github.com/majorcontext/motte/client"
	"github.com/majorcontext/ward/internal/mottediff"
	"github.com/majorcontext/ward/runnerdiff"
	"github.com/majorcontext/ward/runnerproto"
)

func (m MotteFetcher) Diff(ctx context.Context, req runnerproto.Request, grant GrantFunc, lim runnerdiff.Limits) ([]byte, error) {
	return runnerdiff.Diff(ctx, mottediff.Source{C: client.New(m.URL, grant)}, req.BaseTree, req.Tree, lim)
}
