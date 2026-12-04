package gitbin_test

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"testing"
	"time"

	"github.com/majorcontext/ward/internal/gitremote"
	"github.com/majorcontext/ward/internal/gitremote/gitbin"
	"github.com/majorcontext/ward/internal/gitremote/remotetest"
)

func TestConformance(t *testing.T) {
	t.Parallel()
	remotetest.Run(t, remotetest.Impl{New: func(t *testing.T) (gitremote.Remote, string) {
		dir := t.TempDir()
		if out, err := exec.Command("git", "init", "-q", "--bare", dir).CombinedOutput(); err != nil {
			t.Fatalf("git init: %v\n%s", err, out)
		}
		return gitbin.Runner{Home: t.TempDir(), Timeout: time.Minute}, "file://" + dir
	}, Fail: func(t *testing.T, k gitremote.Kind) (gitremote.Remote, string) {
		url := "http://127.0.0.1:1/r.git"
		if k == gitremote.KindAuth {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("WWW-Authenticate", "Basic")
				w.WriteHeader(http.StatusUnauthorized)
			}))
			t.Cleanup(srv.Close)
			url = srv.URL + "/r.git"
		}
		return gitbin.Runner{Home: t.TempDir(), Timeout: time.Minute}, url
	}})
}
