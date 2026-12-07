package gitbin_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"sync"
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

func TestBearerIsMintedForEachRequest(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.URL.Path+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	n := 0
	cred := gitremote.Cred{BearerURL: srv.URL, Bearer: func(context.Context) (string, error) {
		n++
		return fmt.Sprintf("grant-%d", n), nil
	}}
	run := gitbin.Runner{Home: t.TempDir(), Timeout: time.Minute}
	for range 2 {
		if _, err := run.List(t.Context(), srv.URL+"/git/native/r.git", cred); err == nil {
			t.Fatal("List of a missing repository succeeded")
		}
	}
	want := []string{"/git/native/r.git/info/refs Bearer grant-1", "/git/native/r.git/info/refs Bearer grant-2"}
	if !slices.Equal(seen, want) {
		t.Fatalf("requests = %q, want %q", seen, want)
	}
}
