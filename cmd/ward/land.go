package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"go.majorcontext.com/ward/internal/plaintext"
	"go.majorcontext.com/ward/internal/token"
	"go.majorcontext.com/ward/wardapi"
)

const (
	landWaitSecs = 60
	// A wait ends early only for a new state of the land, so a shorter one shows soon that a check ended.
	checkWaitSecs = 10
	maxLandAnswer = 1 << 20
	// queueLimit and queueReadLimit bound the one read that counts the lands before this one.
	queueLimit     = "50"
	queueReadLimit = 5 * time.Second
	// landReadLimit bounds one read of a land: the wait, and a margin for the answer.
	landReadLimit = (landWaitSecs + 15) * time.Second
	// landRetryWindow bounds how long a poll may fail in a row before the command gives up.
	landRetryWindow = 2 * time.Minute
	landRetryFirst  = 500 * time.Millisecond
	landRetryMax    = 10 * time.Second
	// landRetryLast is the time that the last read of the window gets.
	landRetryLast = time.Second
	// homeRetryWindow is longer than a restart of motte.
	homeRetryWindow = time.Minute
	// homeRetryLast is the time that ward needs at most to say home_unknown. A POST gets no shorter limit for the window,
	// because a POST that the command cuts off can have started a land.
	homeRetryLast = 10 * time.Second
)

// accessHeader returns the header and value of WARD_ACCESS_TOKEN, the credential of an identity-aware proxy in front of ward.
// WARD_ACCESS_HEADER names the header. The default cf-access-token is the one that Cloudflare Access reads.
func accessHeader(getenv func(string) string) (name, value string) {
	name = getenv("WARD_ACCESS_HEADER")
	if name == "" {
		name = "cf-access-token"
	}
	return name, getenv("WARD_ACCESS_TOKEN")
}

// mergeBase returns the merge base that git finds for the branch and the target ref in the working tree dir. It reads the
// local branch, else the remote-tracking branch of remote, and the remote-tracking ref of the target.
func mergeBase(ctx context.Context, dir, remote, branch, ref string) (string, error) {
	rev := func(candidates ...string) string {
		for _, c := range candidates {
			if exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--verify", "--quiet", c+"^{commit}").Run() == nil {
				return c
			}
		}
		return ""
	}
	head, target := rev("refs/heads/"+branch, "refs/remotes/"+remote+"/"+branch), rev("refs/remotes/"+remote+"/"+ref)
	if head == "" || target == "" {
		return "", fmt.Errorf("the working tree %s has no branch %s or no remote-tracking ref %s/%s: fetch first", dir, branch, remote, ref)
	}
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "merge-base", head, target).Output()
	if err != nil {
		return "", fmt.Errorf("git merge-base %s %s: %w", head, target, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// runLand is `ward land [--ref REF] [--delete-branch=false] [-C DIR] [--remote NAME] [--base COMMIT] REPO BRANCH`. It returns the exit code: 0 landed, 1 refused or failed, 2 usage.
func runLand(ctx context.Context, args []string, getenv func(string) string, now func() time.Time, stdout, stderr io.Writer) int {
	stdout, stderr = plaintext.Writer(stdout), plaintext.Writer(stderr)
	fs := flag.NewFlagSet("land", flag.ContinueOnError)
	ref := fs.String("ref", "main", "ref to land on")
	del := fs.Bool("delete-branch", true, "delete the branch after it landed; --delete-branch=false keeps it")
	dir := fs.String("C", ".", "git working tree that holds the branch")
	remote := fs.String("remote", "origin", "git remote that tracks the repository")
	baseFlag := fs.String("base", "", "commit that the branch was built on, sent as is")
	cancel := fs.String("cancel", "", "cancel the land with this ID, with an operator token, and land nothing")
	const usage = "WARD_URL=... ward land [--ref REF] [--delete-branch=false] [-C DIR] [--remote NAME] [--base COMMIT] REPO BRANCH | --cancel ID"
	if code, done := parseFlags(fs, args, usage, stdout, stderr); done {
		return code
	}
	if fs.NArg() != 2 && *cancel == "" || *cancel != "" && (fs.NArg() != 0 || fs.NFlag() != 1) || getenv("WARD_URL") == "" {
		fmt.Fprintln(stderr, "usage: "+usage)
		return 2
	}
	if *cancel != "" {
		return cancelLand(ctx, *cancel, getenv, now, stdout, stderr)
	}
	repo, branch := fs.Arg(0), fs.Arg(1)
	from, err := newCaller(getenv, token.ScopeLand, repo, now)
	if err != nil {
		fmt.Fprintln(stderr, "ward land:", err)
		return 2
	}
	base := *baseFlag
	if base == "" {
		if exec.CommandContext(ctx, "git", "-C", *dir, "rev-parse", "--git-dir").Run() == nil {
			if base, err = mergeBase(ctx, *dir, *remote, branch, *ref); err != nil {
				fmt.Fprintln(stderr, "ward land:", err)
				return 2
			}
		}
	}
	c := &landClient{base: strings.TrimRight(getenv("WARD_URL"), "/"), caller: from}
	body, _ := json.Marshal(wardapi.LandRequest{Repo: repo, Ref: *ref, Branch: branch, Base: base, DeleteBranch: *del})
	cur, code := c.start(ctx, body, stderr)
	if code != 0 {
		return code
	}
	fmt.Fprintln(stdout, "land", cur.ID)
	if cur.State == wardapi.LandQueued {
		fmt.Fprintln(stdout, c.queueLine(ctx, repo, cur))
	}
	announced, waived, reused, ended := false, map[string]bool{}, map[string]bool{}, map[string]bool{}
	for {
		for _, ck := range cur.Checks {
			if ck.State == wardapi.CheckWaived && !waived[ck.Name] {
				waived[ck.Name] = true
				fmt.Fprintf(stdout, "waived %s (until %s)\n", ck.Name, ck.Until)
			}
			if text := judged(ck); ck.Reused && !reused[text] {
				reused[text] = true
				fmt.Fprintln(stdout, "reused", text)
			}
		}
		if !announced && cur.State == wardapi.LandChecking {
			announced = true
			for _, ck := range cur.Checks {
				if ck.State != wardapi.CheckPass && ck.State != wardapi.CheckFlaky && ck.State != wardapi.CheckWaived {
					fmt.Fprintln(stdout, "checking", judged(ck))
				}
			}
		}
		for _, ck := range cur.Checks {
			word := map[wardapi.CheckStatus]string{wardapi.CheckPass: "passed", wardapi.CheckFlaky: "passed", wardapi.CheckFail: "failed"}[ck.State]
			if line := word + " " + judged(ck); word != "" && !ck.Reused && !ended[line+" "+ck.Tree] {
				ended[line+" "+ck.Tree] = true
				fmt.Fprintln(stdout, line)
			}
		}
		switch cur.State {
		case wardapi.LandLanded:
			printLanded(stdout, cur, branch, repo)
			return 0
		case wardapi.LandFailed:
			return printLandError(stderr, cur.Error)
		}
		wait := landWaitSecs
		if cur.State == wardapi.LandChecking {
			wait = checkWaitSecs
		}
		path := "/v1/lands/" + cur.ID + "?wait=" + strconv.Itoa(wait) + "&state=" + string(cur.State)
		if cur, code = c.poll(ctx, cur.ID, path, stderr); code != 0 {
			return code
		}
	}
}

// queueLine says how many lands the land id waits for. The land does not need the number, so a failed read changes only the line.
func (c *landClient) queueLine(ctx context.Context, repo string, cur wardapi.Land) string {
	const unknown = "queued, and other lands can be before this one"
	if registered(c.source) {
		return unknown
	}
	raw, fail := c.do(ctx, http.MethodGet, "/v1/lands?"+url.Values{"repo": {repo}, "ref": {cur.Ref}, "limit": {queueLimit}}.Encode(), nil, queueReadLimit)
	var list wardapi.LandList
	if fail != nil || json.Unmarshal(raw, &list) != nil {
		return unknown
	}
	n, older := 0, false
	for _, l := range list.Items {
		if older && !l.State.Ended() {
			n++
		}
		older = older || l.ID == cur.ID
	}
	switch {
	case !older:
		return unknown
	case list.Cursor != "" && !list.Items[len(list.Items)-1].State.Ended():
		return fmt.Sprintf("queued, waiting for at least %d lands before this one", n)
	case n == 0:
		return "queued"
	case n == 1:
		return "queued, waiting for 1 land before this one"
	}
	return fmt.Sprintf("queued, waiting for %d lands before this one", n)
}

func cancelLand(ctx context.Context, id string, getenv func(string) string, now func() time.Time, stdout, stderr io.Writer) int {
	from, err := newCaller(getenv, token.ScopeOperator, "", now)
	if err != nil {
		fmt.Fprintln(stderr, "ward land:", err)
		return 2
	}
	c := &landClient{base: strings.TrimRight(getenv("WARD_URL"), "/"), caller: from}
	l, fail := c.send(ctx, http.MethodDelete, "/v1/lands/"+url.PathEscape(id), nil, landReadLimit)
	switch {
	case fail != nil:
		fmt.Fprintln(stderr, "ward land:", fail.msg)
		return fail.exit
	case l.State == wardapi.LandLanding:
		fmt.Fprintf(stderr, "ward land: the final call of land %s has begun, so it can still land\n", id)
		return 1
	case l.State.Ended() && (l.Error == nil || l.Error.Code != wardapi.CodeLandCanceled):
		fmt.Fprintf(stderr, "ward land: the cancel did not end land %s: it is %s\n", id, l.State)
		return 1
	}
	fmt.Fprintln(stdout, "canceled", id)
	return 0
}

// poll reads a land that the server has accepted. The land goes on without the client, so a transport error or a 5xx answer
// is tried again with a growing pause until landRetryWindow passes without one good answer.
func (c *landClient) poll(ctx context.Context, id, path string, stderr io.Writer) (wardapi.Land, int) {
	var deadline time.Time
	pause := landRetryFirst
	goesOn := fmt.Sprintf("land %s may still finish: read GET /v1/lands/%s on WARD_URL to see its state", id, id)
	for {
		limit := landReadLimit
		if !deadline.IsZero() {
			limit = min(limit, time.Until(deadline))
		}
		out, fail := c.send(ctx, http.MethodGet, path, nil, limit)
		if fail == nil {
			return out, 0
		}
		if !fail.transient {
			fmt.Fprintf(stderr, "ward land: %s; %s\n", fail.msg, goesOn)
			return wardapi.Land{}, fail.exit
		}
		if deadline.IsZero() {
			deadline = time.Now().Add(landRetryWindow)
		}
		if ctx.Err() != nil || time.Until(deadline) <= landRetryLast {
			fmt.Fprintf(stderr, "ward land: lost contact with the server (%s); %s\n", fail.msg, goesOn)
			return wardapi.Land{}, 1
		}
		fmt.Fprintf(stderr, "ward land: %s; reading land %s again\n", fail.msg, id)
		select {
		case <-time.After(min(pause, time.Until(deadline)-landRetryLast)):
		case <-ctx.Done():
		}
		pause = min(pause*2, landRetryMax)
	}
}

// noRedirect never follows a redirect, so a credential header never reaches another origin.
var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

type landClient struct {
	base string
	caller
}

// callFailure is a failed request. A transient one may succeed when repeated.
type callFailure struct {
	exit      int
	msg       string
	transient bool
	noHome    bool
}

// start sends the POST. Each POST can make a new land, so it is sent again only after the one answer that says that no land
// started and that can pass by itself: ward does not know the home of the repository while its motte gives no answer.
func (c *landClient) start(ctx context.Context, body []byte, stderr io.Writer) (wardapi.Land, int) {
	deadline, pause := time.Now().Add(homeRetryWindow), landRetryFirst
	for {
		out, fail := c.send(ctx, http.MethodPost, "/v1/lands", body, landReadLimit)
		if fail == nil {
			return out, 0
		}
		if !fail.noHome || ctx.Err() != nil || time.Until(deadline) <= pause+homeRetryLast {
			fmt.Fprintln(stderr, "ward land:", fail.msg)
			return wardapi.Land{}, fail.exit
		}
		fmt.Fprintf(stderr, "ward land: %s; asking again\n", fail.msg)
		select {
		case <-time.After(pause):
		case <-ctx.Done():
		}
		pause = min(pause*2, landRetryMax)
	}
}

func (c *landClient) send(ctx context.Context, method, path string, body []byte, limit time.Duration) (wardapi.Land, *callFailure) {
	raw, fail := c.do(ctx, method, path, body, limit)
	if fail != nil {
		return wardapi.Land{}, fail
	}
	var out wardapi.Land
	if json.Unmarshal(raw, &out) != nil || out.ID == "" {
		return wardapi.Land{}, &callFailure{exit: 1, msg: "the answer holds no land", transient: true}
	}
	return out, nil
}

// do returns the body of a 200 or 202 answer.
func (c *landClient) do(ctx context.Context, method, path string, body []byte, limit time.Duration) ([]byte, *callFailure) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(body))
	if err != nil {
		return nil, &callFailure{exit: 2, msg: "WARD_URL is not a URL"}
	}
	if err := c.authorize(req.Header); err != nil {
		return nil, &callFailure{exit: 1, msg: "the request is not signed: " + err.Error(), transient: true}
	}
	resp, err := noRedirect.Do(req)
	if err != nil {
		return nil, &callFailure{exit: 1, msg: "the request failed", transient: true}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxLandAnswer))
	ok := resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusAccepted
	if err != nil && (ok || resp.StatusCode >= 500) {
		return nil, &callFailure{exit: 1, msg: "the answer was cut off", transient: true}
	}
	if !ok && resp.StatusCode != http.StatusAccepted {
		fail := &callFailure{exit: 1, transient: resp.StatusCode >= 500}
		var env wardapi.ErrorBody
		if err != nil || json.Unmarshal(raw, &env) != nil {
			fail.msg = fmt.Sprintf("status %d with no JSON body", resp.StatusCode)
		} else {
			fail.msg = fmt.Sprintf("status %d: %s: %s", resp.StatusCode, env.Error.Code, env.Error.Message)
			fail.noHome = env.Error.Code == wardapi.CodeHomeUnknown && env.Error.Details["refused"] != true
		}
		return nil, fail
	}
	return raw, nil
}

func printLanded(stdout io.Writer, out wardapi.Land, branch, repo string) {
	fmt.Fprintf(stdout, "landed %s on %s %s\ntip %s\ngeneration %d\n", branch, repo, out.Ref, out.Tip, out.Generation)
	if out.FastForward {
		fmt.Fprintln(stdout, "fast-forward")
	}
	for _, c := range out.Commits {
		fmt.Fprintf(stdout, "%s -> %s\n", c.Old, c.New)
	}
	if out.BranchDeleted {
		fmt.Fprintln(stdout, "branch deleted")
	}
}

func printLandError(stderr io.Writer, e *wardapi.Error) int {
	if e == nil {
		fmt.Fprintln(stderr, "ward land: the land failed")
		return 1
	}
	fmt.Fprintf(stderr, "ward land: %s: %s\n", e.Code, e.Message)
	switch e.Code {
	case wardapi.CodeLandConflict:
		paths, _ := e.Details["paths"].([]any)
		for _, p := range paths {
			fmt.Fprintln(stderr, p)
		}
	case wardapi.CodeCheckFailed:
		for _, k := range []string{"check", "summary", "log_url"} {
			fmt.Fprintf(stderr, "%s: %v\n", k, e.Details[k])
		}
	}
	return 1
}

// judged names a check of a land, with the tree when that is a view, because one name can stand for two entries.
func judged(ck wardapi.LandCheck) string {
	if !ck.View {
		return ck.Name
	}
	return fmt.Sprintf("%s on its inputs (tree %.12s)", ck.Name, ck.Tree)
}
