package main

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type failTransport struct{ used bool }

func (f *failTransport) RoundTrip(*http.Request) (*http.Response, error) {
	f.used = true
	return nil, errors.New("network used")
}

func writeChecks(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".ward"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".ward", "checks.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// A laptop run must never reach a server: a pass there would stand for a land.
func TestLocalCheckRunsInOrderExitsOnFailureAndUsesNoNetwork(t *testing.T) {
	ft := &failTransport{}
	old := http.DefaultTransport
	http.DefaultTransport = ft
	t.Cleanup(func() { http.DefaultTransport = old })
	dir := writeChecks(t, `{"checks":[
		{"name":"ok","run":["sh","-c","echo hello-from-ok"]},
		{"name":"bad","run":["sh","-c","echo oops >&2; exit 3"]},
		{"name":"after","run":["true"]},
	]}`)

	var out, errb bytes.Buffer
	if code := runLocalCheck(t.Context(), []string{"--dir", dir}, time.Now, &out, &errb); code != 1 {
		t.Fatalf("exit %d, want 1\n%s", code, out.String())
	}
	s := out.String()
	sum := s[strings.Index(s, "== summary"):]
	iOK, iBad, iAfter := strings.Index(sum, "pass  ok"), strings.Index(sum, "fail  bad"), strings.Index(sum, "pass  after")
	if iOK < 0 || iBad < iOK || iAfter < iBad {
		t.Fatalf("summary out of order or incomplete:\n%s", sum)
	}
	if !strings.Contains(s, "hello-from-ok") || !strings.Contains(errb.String(), "oops") {
		t.Fatalf("output not streamed: %q %q", s, errb.String())
	}
	if ft.used {
		t.Fatal("ward check used the network")
	}

	out.Reset()
	if code := runLocalCheck(t.Context(), []string{"--dir", dir, "--only", "ok"}, time.Now, &out, &errb); code != 0 || strings.Contains(out.String(), "bad") {
		t.Fatalf("--only ok: exit %d\n%s", code, out.String())
	}
	if code := runLocalCheck(t.Context(), []string{"--dir", dir, "--only", "nope"}, time.Now, &out, &errb); code != 2 {
		t.Fatalf("unknown --only: exit %d, want 2", code)
	}
	if code := runLocalCheck(t.Context(), []string{"--dir", t.TempDir()}, time.Now, &out, &errb); code != 2 {
		t.Fatalf("missing file: exit %d, want 2", code)
	}
}

func TestLocalCheckWithInputsSeesOnlyItsInputs(t *testing.T) {
	t.Parallel()
	dir := writeChecks(t, `{"checks":[
		{"name":"view","inputs":["a/in","tool"],"run":["sh","-c","./tool && test -L a/in/link && test ! -e a/out && test ! -e .ward"]},
		{"name":"missing","inputs":["a/in"],"run":["cat","a/out"]},
		{"name":"whole","run":["cat","a/out"]},
	]}`)
	for name, content := range map[string]string{"a/in/f": "f", "a/in/link": "symlink:f", "a/out": "o", "tool": "#!/bin/sh\n"} {
		writeFile(t, filepath.Join(dir, name), content)
	}
	if err := os.Chmod(filepath.Join(dir, "tool"), 0o755); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	code := runLocalCheck(t.Context(), []string{"--dir", dir}, time.Now, &out, &errb)
	if s := out.String(); code != 1 || !strings.Contains(s, "pass  view") || !strings.Contains(s, "fail  missing") || !strings.Contains(s, "pass  whole") {
		t.Fatalf("exit %d\n%s%s", code, s, errb.String())
	}
}
