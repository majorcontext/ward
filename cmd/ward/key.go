package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"go.majorcontext.com/motte/api"
	"go.majorcontext.com/motte/signing"

	"go.majorcontext.com/ward/internal/token"
)

const (
	keyUsage     = "WARD_URL=... ward key add --principal P --public-key FILE|- --class enclave|file|server [--scope land] --repo R [--repo R]... | list | repos --repo R [--repo R]... KID | revoke KID"
	maxPublicKey = 1 << 16
)

func readPublicKey(path string, stdin io.Reader) (string, error) {
	if path != "-" {
		f, err := os.Open(path)
		if err != nil {
			return "", err
		}
		defer f.Close()
		stdin = f
	}
	raw, err := io.ReadAll(io.LimitReader(stdin, maxPublicKey))
	if err != nil {
		return "", err
	}
	text := strings.TrimSpace(string(raw))
	if _, err := signing.ParsePublic(text); err != nil {
		return "", fmt.Errorf("%s is not the base64 of an ML-DSA-65 public key", path)
	}
	return text, nil
}

// runKey is `ward key add|list|repos|revoke`. The service accepts it only with an operator token, as `ward token`.
func runKey(ctx context.Context, args []string, getenv func(string) string, now func() time.Time, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) < 1 {
		fmt.Fprintln(stderr, "usage: "+keyUsage)
		return 2
	}
	if isHelp(args[0]) {
		fmt.Fprintln(stdout, "usage: "+keyUsage)
		return 0
	}
	fs := flag.NewFlagSet("key "+args[0], flag.ContinueOnError)
	principal := fs.String("principal", "", "the person, such as an email, or the name of the other server")
	pubFile := fs.String("public-key", "", "file of the base64 public key, or - for standard input")
	class := fs.String("class", "", "enclave, file or server")
	scope := fs.String("scope", "land", "land")
	var repos repoList
	fs.Var(&repos, "repo", "repository text such as native:repo_X (repeatable)")
	if code, done := parseFlags(fs, args[1:], keyUsage, stdout, stderr); done {
		return code
	}
	want, known := map[string]int{"add": 0, "list": 0, "repos": 1, "revoke": 1}[args[0]]
	if !known || fs.NArg() != want || getenv("WARD_URL") == "" || args[0] == "add" && (*principal == "" || *pubFile == "" || *class == "" || len(repos) == 0) || args[0] == "repos" && len(repos) == 0 {
		fmt.Fprintln(stderr, "usage: "+keyUsage)
		return 2
	}
	fail := func(code int, err error) int {
		fmt.Fprintln(stderr, "ward key "+args[0]+":", err)
		return code
	}
	from, err := newCaller(getenv, token.ScopeOperator, "", now)
	if err != nil {
		return fail(2, err)
	}
	method, path, body := http.MethodGet, "/v1/keys", []byte(nil)
	switch args[0] {
	case "add":
		pub, err := readPublicKey(*pubFile, stdin)
		if err != nil {
			return fail(1, err)
		}
		method = http.MethodPost
		body, _ = json.Marshal(api.CreateKeyRequest{Principal: *principal, PublicKey: pub, Class: *class, Scopes: []string{*scope}, Repos: repos})
	case "repos":
		method, path = http.MethodPut, "/v1/keys/"+url.PathEscape(fs.Arg(0))+"/repos"
		body, _ = json.Marshal(api.KeyRepos{Repos: repos})
	case "revoke":
		method, path = http.MethodDelete, "/v1/keys/"+url.PathEscape(fs.Arg(0))
	}
	raw, err := sendToken(ctx, method, strings.TrimRight(getenv("WARD_URL"), "/")+path, from, body)
	if err != nil {
		return fail(1, err)
	}
	switch args[0] {
	case "add":
		var out api.CreateKeyResponse
		if json.Unmarshal(raw, &out) != nil || out.Kid == "" {
			return fail(1, fmt.Errorf("the answer holds no kid"))
		}
		fmt.Fprintln(stdout, out.Kid)
	case "list":
		var out api.Keys
		if json.Unmarshal(raw, &out) != nil {
			return fail(1, fmt.Errorf("the answer is not a list"))
		}
		w := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		for _, k := range out.Keys {
			state := "active"
			if k.RevokedAt != "" {
				state = "revoked " + k.RevokedAt
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", k.Kid, k.Principal, k.Class, strings.Join(k.Scopes, ","), strings.Join(k.Repos, ","), state)
		}
		_ = w.Flush()
	}
	return 0
}
