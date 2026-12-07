package runner_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/majorcontext/motte/api"
	"github.com/majorcontext/ward/internal/runner"
	"github.com/majorcontext/ward/runnerdiff"
	"github.com/majorcontext/ward/runnerdiff/runnerdifftest"
	"github.com/majorcontext/ward/runnerproto"
)

func TestMotteDiffMatchesTheCases(t *testing.T) {
	t.Parallel()
	m := runnerdifftest.NewMem()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/vcs/trees/", func(w http.ResponseWriter, r *http.Request) {
		got, err := m.Trees(r.Context(), strings.TrimPrefix(r.URL.Path, "/v1/vcs/trees/"))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		var out api.Trees
		for sha, es := range got {
			tree := api.Tree{SHA: sha}
			for _, e := range es {
				tree.Entries = append(tree.Entries, api.TreeEntry{Name: base64.StdEncoding.EncodeToString([]byte(e.Name)), Mode: e.Mode, SHA: e.SHA, Size: e.Size})
			}
			out.Trees = append(out.Trees, tree)
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("/v1/vcs/blobs/batch", func(w http.ResponseWriter, r *http.Request) {
		var req api.BlobsRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		got, _ := m.Blobs(r.Context(), req.SHAs)
		var out api.Blobs
		for _, b := range got {
			out.Blobs = append(out.Blobs, base64.StdEncoding.EncodeToString(b))
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	grant := func(context.Context) (string, error) { return "grant", nil }
	runnerdifftest.Run(t, func(_ *testing.T, f runnerdifftest.Files) string { return m.Store(f) }, func(ctx context.Context, base, tree string, lim runnerdiff.Limits) ([]byte, error) {
		return runner.MotteFetcher{URL: srv.URL}.Diff(ctx, runnerproto.Request{BaseTree: base, Tree: tree}, grant, lim)
	})
}
