package fakesyncer_test

import (
	"context"
	"github.com/majorcontext/ward/internal/gitremote"
	"github.com/majorcontext/ward/internal/syncer"
	"testing"

	"github.com/majorcontext/ward/internal/syncer/fakesyncer"
	"github.com/majorcontext/ward/internal/syncer/syncertest"
)

type world struct{ *fakesyncer.World }

func (w world) Syncer() syncer.Syncer { return fakesyncer.New(w.World) }
func (world) SourceURL() string       { return "source" }
func (world) RemoteURL() string       { return "remote" }
func (world) ObjectsPerCommit() int   { return 1 }
func (w world) Refs(url string) map[string]string {
	refs, _ := w.Remote.List(context.Background(), url, gitremote.Cred{})
	return refs
}

func TestFakeSyncerConforms(t *testing.T) {
	t.Parallel()
	syncertest.Run(t, func(*testing.T) syncertest.World { return world{fakesyncer.NewWorld()} })
}
