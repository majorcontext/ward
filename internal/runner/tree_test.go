package runner_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"go.majorcontext.com/motte/api"
	"go.majorcontext.com/ward/internal/runner"
	"go.majorcontext.com/ward/runnerproto"
)

func entry(name, mode, sha string) api.TreeEntry {
	return api.TreeEntry{Name: base64.StdEncoding.EncodeToString([]byte(name)), Mode: mode, SHA: sha}
}

func TestMotteFetcherWritesTheExactTree(t *testing.T) {
	t.Parallel()
	blobs := map[string]string{"b1": "echo hi\n", "b2": "package x\n", "b3": "run.sh", "b4": "deep\n"}
	for _, tc := range []struct {
		name, commitTree, want string
		root                   []api.TreeEntry
	}{
		{"tree", "t0", "", []api.TreeEntry{entry("run.sh", "100755", "b1"), entry("pkg", "40000", "t1"), entry("link", "120000", "b3")}},
		{"other tree", "tX", "has tree tX", nil},
		{"escaping name", "t0", "unsafe entry name", []api.TreeEntry{entry("..", "40000", "t1")}},
		{"submodule", "t0", "mode 160000", []api.TreeEntry{entry("sub", "160000", "b1")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("/v1/vcs/commits/", func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(api.Commit{Tree: tc.commitTree})
			})
			mux.HandleFunc("/v1/vcs/trees/", func(w http.ResponseWriter, r *http.Request) {
				all := []api.Tree{{SHA: "t0", Entries: tc.root}, {SHA: "t1", Entries: []api.TreeEntry{entry("x.go", "100644", "b2"), entry("deep", "40000", "t2")}}, {SHA: "t2", Entries: []api.TreeEntry{entry("d.txt", "100644", "b4")}}}
				out := api.Trees{Trees: all[:2]}
				switch {
				case strings.HasSuffix(r.URL.Path, "t1"):
					out.Trees = all[1:2]
				case strings.HasSuffix(r.URL.Path, "t2"):
					out.Trees = all[2:]
				}
				_ = json.NewEncoder(w).Encode(out)
			})
			mux.HandleFunc("/v1/vcs/blobs/batch", func(w http.ResponseWriter, r *http.Request) {
				var req api.BlobsRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				var out api.Blobs
				for _, s := range req.SHAs {
					out.Blobs = append(out.Blobs, base64.StdEncoding.EncodeToString([]byte(blobs[s])))
				}
				_ = json.NewEncoder(w).Encode(out)
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()
			dir := t.TempDir()
			f := runner.MotteFetcher{URL: srv.URL}
			err := f.Fetch(t.Context(), runnerproto.Request{Commit: "c", Tree: "t0"}, staticGrant, dir)
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("error %v, want %q", err, tc.want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got, _ := os.ReadFile(filepath.Join(dir, "pkg", "x.go")); string(got) != "package x\n" {
				t.Errorf("pkg/x.go = %q", got)
			}
			if got, _ := os.ReadFile(filepath.Join(dir, "pkg", "deep", "d.txt")); string(got) != "deep\n" {
				t.Errorf("pkg/deep/d.txt = %q", got)
			}
			if st, _ := os.Stat(filepath.Join(dir, "pkg", "deep")); st == nil || st.Mode().Perm() != 0o777 {
				t.Errorf("pkg/deep mode %v, want 0777", st)
			}
			if st, _ := os.Stat(filepath.Join(dir, "run.sh")); st == nil || st.Mode().Perm()&0o111 == 0 {
				t.Error("run.sh is not executable")
			}
			if l, _ := os.Readlink(filepath.Join(dir, "link")); l != "run.sh" {
				t.Errorf("link -> %q", l)
			}
		})
	}
}

func TestMotteFetcherRefusesATreeThatExpandsPastItsLimits(t *testing.T) {
	t.Parallel()
	const depth = 10
	trees := []api.Tree{{SHA: "t0", Entries: []api.TreeEntry{{Name: base64.StdEncoding.EncodeToString([]byte("f")), Mode: "100644", SHA: "b", Size: 10}}}}
	for i := 1; i <= depth; i++ {
		prev := "t" + strconv.Itoa(i-1)
		trees = append(trees, api.Tree{SHA: "t" + strconv.Itoa(i), Entries: []api.TreeEntry{entry("a", "40000", prev), entry("b", "40000", prev)}})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/vcs/commits/", func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(api.Commit{Tree: "t10"}) })
	mux.HandleFunc("/v1/vcs/trees/", func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(api.Trees{Trees: trees}) })
	mux.HandleFunc("/v1/vcs/blobs/batch", func(w http.ResponseWriter, r *http.Request) {
		var req api.BlobsRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		out := api.Blobs{}
		for range req.SHAs {
			out.Blobs = append(out.Blobs, "")
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	for _, tc := range []struct {
		name string
		f    runner.MotteFetcher
		want string
	}{
		{"directories", runner.MotteFetcher{MaxDirs: 100}, "directories"},
		{"files", runner.MotteFetcher{MaxFiles: 100}, "files"},
		{"bytes", runner.MotteFetcher{MaxBytes: 1000}, "bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.f.URL = srv.URL
			err := tc.f.Fetch(t.Context(), runnerproto.Request{Commit: "c", Tree: "t10"}, staticGrant, t.TempDir())
			if err == nil || !strings.Contains(err.Error(), "more than") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v, want a limit on %s", err, tc.want)
			}
		})
	}
}

func TestMotteFetcherRefusesAPathThatIsTooLong(t *testing.T) {
	t.Parallel()
	for what, tc := range map[string]struct{ depth, name int }{"many levels": {2100, 1}, "long names": {20, 250}} {
		t.Run(what, func(t *testing.T) {
			trees := []api.Tree{{SHA: "t0"}}
			for i := 1; i <= tc.depth; i++ {
				trees = append(trees, api.Tree{SHA: "t" + strconv.Itoa(i), Entries: []api.TreeEntry{entry(strings.Repeat("d", tc.name), "40000", "t"+strconv.Itoa(i-1))}})
			}
			mux := http.NewServeMux()
			mux.HandleFunc("/v1/vcs/commits/", func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(api.Commit{Tree: "t" + strconv.Itoa(tc.depth)})
			})
			mux.HandleFunc("/v1/vcs/trees/", func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(api.Trees{Trees: trees}) })
			srv := httptest.NewServer(mux)
			defer srv.Close()
			err := runner.MotteFetcher{URL: srv.URL}.Fetch(t.Context(), runnerproto.Request{Commit: "c", Tree: "t" + strconv.Itoa(tc.depth)}, staticGrant, t.TempDir())
			if err == nil || !strings.Contains(err.Error(), "path longer than 4095 bytes") {
				t.Fatalf("error %v, want the limit of a path", err)
			}
		})
	}
}

func TestMotteFetcherStopsAtTheFirstTreeOverALimit(t *testing.T) {
	t.Parallel()
	for what, tc := range map[string]struct {
		files, name int
		want        string
	}{"long name": {1, 5000, "path longer than 4095 bytes"}, "many entries": {30, 9, "more than 20 directories and files"}} {
		t.Run(what, func(t *testing.T) {
			var dirs, files []api.TreeEntry
			for i := range 9 {
				dirs = append(dirs, entry("d"+strconv.Itoa(i), "40000", "t"+strconv.Itoa(i)))
			}
			for i := range tc.files {
				files = append(files, entry(fmt.Sprintf("%0*d", tc.name, i), "100644", "b"))
			}
			var calls atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc("/v1/vcs/commits/", func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(api.Commit{Tree: "top"}) })
			mux.HandleFunc("/v1/vcs/trees/{sha}", func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				out := api.Tree{SHA: r.PathValue("sha"), Entries: files}
				if out.SHA == "top" {
					out.Entries = dirs
				}
				_ = json.NewEncoder(w).Encode(api.Trees{Trees: []api.Tree{out}})
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()
			f := runner.MotteFetcher{URL: srv.URL, MaxDirs: 10, MaxFiles: 10}
			err := f.Fetch(t.Context(), runnerproto.Request{Commit: "c", Tree: "top"}, staticGrant, t.TempDir())
			if err == nil || !strings.Contains(err.Error(), tc.want) || calls.Load() != 2 {
				t.Fatalf("error %v after %d trees, want %q after 2", err, calls.Load(), tc.want)
			}
		})
	}
}

func TestMotteFetcherRefusesTooManyBytesOfPaths(t *testing.T) {
	t.Parallel()
	const levels = 15
	var files, dirs []api.TreeEntry
	for i := range 300 {
		files = append(files, entry(fmt.Sprintf("%0250d", i), "100644", "blob"))
		dirs = append(dirs, entry(fmt.Sprintf("%0250d", i), "40000", "files"))
	}
	trees := []api.Tree{{SHA: "files", Entries: files}, {SHA: "t0", Entries: dirs}}
	for i := 1; i < levels; i++ {
		trees = append(trees, api.Tree{SHA: "t" + strconv.Itoa(i), Entries: []api.TreeEntry{entry(strings.Repeat("d", 250), "40000", "t"+strconv.Itoa(i-1))}})
	}
	top := "t" + strconv.Itoa(levels-1)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/vcs/commits/", func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(api.Commit{Tree: top}) })
	mux.HandleFunc("/v1/vcs/trees/", func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(api.Trees{Trees: trees}) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	err := runner.MotteFetcher{URL: srv.URL}.Fetch(t.Context(), runnerproto.Request{Commit: "c", Tree: top}, staticGrant, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "bytes of paths") {
		t.Fatalf("error %v, want the limit of all paths", err)
	}
}

func staticGrant(context.Context) (string, error) { return "g", nil }
