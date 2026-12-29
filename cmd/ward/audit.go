package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"go.majorcontext.com/motte/api"
	"go.majorcontext.com/motte/meta"

	"go.majorcontext.com/ward/internal/plaintext"
	"go.majorcontext.com/ward/internal/token"
)

const auditUsage = "WARD_URL=... ward audit [--principal P] [--kid KID] [--repo R] [--since RFC3339|DURATION]"

func runAudit(ctx context.Context, args []string, getenv func(string) string, now func() time.Time, stdout, stderr io.Writer) int {
	stdout, stderr = plaintext.Writer(stdout), plaintext.Writer(stderr)
	fs := flag.NewFlagSet("audit", flag.ContinueOnError)
	principal := fs.String("principal", "", "only rows of this person")
	kid := fs.String("kid", "", "only rows of this device or agent key")
	repo := fs.String("repo", "", "only rows of this repository text")
	since := fs.String("since", "", "only rows from this time: RFC 3339, or a duration such as 24h before now")
	if code, done := parseFlags(fs, args, auditUsage, stdout, stderr); done {
		return code
	}
	if fs.NArg() != 0 || getenv("WARD_URL") == "" {
		fmt.Fprintln(stderr, "usage: "+auditUsage)
		return 2
	}
	fail := func(code int, err error) int {
		fmt.Fprintln(stderr, "ward audit:", err)
		return code
	}
	if d, err := time.ParseDuration(*since); err == nil {
		*since = now().Add(-d).UTC().Format(time.RFC3339)
	}
	from, err := newCaller(getenv, token.ScopeOperator, "", now)
	if err != nil {
		return fail(2, err)
	}
	q := url.Values{"principal": {*principal}, "kid": {*kid}, "repo": {*repo}, "since": {*since}, "limit": {strconv.Itoa(meta.MaxAuditPage)}}
	w := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	for more := true; more; more = q.Get("cursor") != "" {
		raw, err := sendToken(ctx, http.MethodGet, strings.TrimRight(getenv("WARD_URL"), "/")+"/v1/audit?"+q.Encode(), from, nil)
		if err != nil {
			return fail(1, err)
		}
		var page api.AuditPage
		if json.Unmarshal(raw, &page) != nil {
			return fail(1, errors.New("the answer is not a page of the audit trail"))
		}
		for _, e := range page.Entries {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", e.At, e.Route, e.Repo, e.Ref, e.Result, e.Principal, e.Device, e.Class, e.Agent, e.Label)
		}
		if err := w.Flush(); err != nil {
			return fail(1, err)
		}
		q.Set("cursor", page.Cursor)
	}
	return 0
}
