package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"go.majorcontext.com/ward/internal/checkoutput"
	"go.majorcontext.com/ward/internal/token"
	"go.majorcontext.com/ward/internal/wardtest"
	"go.majorcontext.com/ward/runnerproto"
	"go.majorcontext.com/ward/wardapi"
)

func TestAPublicReaderReadsTheOutputOfAChosenCheck(t *testing.T) {
	h := newLandHarness(t)
	entry := func(more string) string {
		return `[{"repo":"` + h.Repo + `","refs":["main"],"checks":["unit","guard"],"outputs":["unit"]` + more + `}]`
	}
	o := wardtest.Opts{NoMirror: true, PullKids: []string{"c"}, Env: map[string]string{"WARD_PUBLIC_LANDS": entry("")}}
	p := h.startWard(o)
	base := h.seedChecked(`{"checks":[{"name":"unit","run":["true"],"timeout_seconds":60},{"name":"guard","run":["true"],"timeout_seconds":60}]}`)
	reader := h.Token(token.ScopeLandsRead, h.Repo)
	call := func(method, path, tok, body string) *http.Response {
		req, _ := http.NewRequestWithContext(t.Context(), method, p.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		resp.Body = io.NopCloser(strings.NewReader(string(raw)))
		return resp
	}
	runs := map[string]string{}
	land := func(branch, status, want string) landState {
		h.branchFrom(base, branch, strings.ReplaceAll(branch, "/", "-"), branch)
		l := h.awaitLand(p, h.postLand(p, "main", branch, nil).ID, "checking")
		for range 2 {
			_, lease := p.poll("c", runnerproto.IsolationGVisor)
			name := lease.Request.Check.Name
			if asked := lease.OutputBytes == checkoutput.MaxBytes; asked != (name == "unit") {
				t.Errorf("%s: ward asked for %d bytes", name, lease.OutputBytes)
			}
			runs[branch+" "+name] = lease.Request.RequestID
			post := func(status, text string, omitted int64) int {
				raw, _ := json.Marshal(runnerproto.Result{RequestID: lease.Request.RequestID, Status: runnerproto.Status(status), Output: &runnerproto.Output{Text: []byte(text), OmittedBytes: omitted, OmittedLines: 2}})
				return call("POST", runnerproto.ResultsPath, h.checkToken(h.Repo), string(raw)).StatusCode
			}
			if got := post("pass", strings.Repeat("x", checkoutput.MaxBytes+1), 0); got != http.StatusBadRequest {
				t.Errorf("an output over the limit = %d", got)
			}
			if got := post("pass", "x", -1); got != http.StatusBadRequest {
				t.Errorf("a negative number = %d", got)
			}
			result := map[bool]string{true: status, false: "pass"}[name == "unit"]
			if got := post(result, "\x1b[31mred\x1b[0m "+branch+"\xff\n", 7); got != http.StatusOK {
				t.Errorf("result with an output = %d", got)
			}
			if got := post(result, "late", 0); got != http.StatusOK {
				t.Errorf("a second result = %d", got)
			}
		}
		return h.awaitLand(p, l.ID, want)
	}
	landed, failed := land("feature/good", "pass", "landed"), land("feature/bad", "fail", "failed")
	output := func(l landState, run string) *http.Response {
		return call("GET", "/v1/lands/"+l.ID+"/checks/"+runs[run]+"/output", reader, "")
	}
	got := output(landed, "feature/good unit")
	body, _ := io.ReadAll(got.Body)
	if got.StatusCode != http.StatusOK || string(body) != "red feature/good?\n" {
		t.Fatalf("output = %d %q", got.StatusCode, body)
	}
	for k, want := range map[string]string{"Content-Type": "text/plain; charset=utf-8", "X-Content-Type-Options": "nosniff", "Cache-Control": "private, max-age=300", "Vary": "Authorization",
		runnerproto.OmittedBytesHeader: "7", runnerproto.OmittedLinesHeader: "2"} {
		if got.Header.Get(k) != want {
			t.Errorf("%s = %q, want %q", k, got.Header.Get(k), want)
		}
	}
	list := func(l landState) string {
		raw, _ := io.ReadAll(call("GET", "/v1/lands/"+l.ID+"/checks", reader, "").Body)
		return string(raw)
	}
	if out := list(landed); strings.Count(out, `"output_available":true`) != 1 || strings.Count(out, `"output_available":false`) != 1 {
		t.Errorf("runs = %s", out)
	}
	unknown, _ := io.ReadAll(call("GET", "/v1/lands/unknown", reader, "").Body)
	for name, r := range map[string]*http.Response{"a check with no opt-in": output(landed, "feature/good guard"), "a failed land": output(failed, "feature/bad unit"), "a run of another land": output(landed, "feature/bad unit")} {
		if raw, _ := io.ReadAll(r.Body); r.StatusCode != http.StatusNotFound || string(raw) != string(unknown) {
			t.Errorf("%s = %d %s", name, r.StatusCode, raw)
		}
	}
	if out := list(failed); strings.Contains(out, `"output_available":true`) {
		t.Errorf("runs of a failed land = %s", out)
	}
	if r := call("GET", "/v1/lands/"+landed.ID+"/checks/"+runs["feature/good unit"]+"/output", h.landToken(h.Repo), ""); r.StatusCode != http.StatusForbidden {
		t.Errorf("output with a land token = %d", r.StatusCode)
	}
	p.Stop()
	o.Env["WARD_PUBLIC_LANDS"] = strings.Replace(entry(`,"unlanded_outputs":true`), `"outputs":["unit"]`, `"outputs":["unit","guard"]`, 1)
	p = h.startWard(o)
	if r := output(landed, "feature/good guard"); r.StatusCode != http.StatusNotFound {
		t.Errorf("an output from before the opt-in = %d", r.StatusCode)
	}
	if raw, _ := io.ReadAll(output(failed, "feature/bad unit").Body); string(raw) != "red feature/bad?\n" {
		t.Errorf("output of a failed land with its opt-in = %q", raw)
	}
}

func TestALandShowsTheOutputOfThePassThatItReused(t *testing.T) {
	h := newLandHarness(t)
	entry := `[{"repo":"` + h.Repo + `","refs":["main"],"checks":["lib-test"],"outputs":["lib-test"]}]`
	o := wardtest.Opts{NoMirror: true, PullKids: []string{"c"}, Env: map[string]string{"WARD_PUBLIC_LANDS": entry}}
	p := h.startWard(o)
	h.projects(`{"checks":[{"name":"lib-test","inputs":["lib"],"run":["true"],"timeout_seconds":60}],"unchecked":["app","site"]}`)
	land := func(branch, file string, runs bool) landState {
		files := h.branchFiles(h.mainTip(), branch, map[string]string{file: branch})
		l := h.postLand(p, "main", branch, nil)
		if runs {
			_, lease := p.poll("c", runnerproto.IsolationGVisor)
			p.result(h.checkToken(h.Repo), map[string]any{"request_id": lease.Request.RequestID, "status": "pass", "output": runnerproto.Output{Text: []byte("ran for " + branch)}})
		}
		l = h.awaitLand(p, l.ID, "landed")
		h.Hist.Files[h.mainTip()] = files
		return l
	}
	first, second := land("feature/lib", "lib/l.txt", true), land("feature/app", "app/a.txt", false)
	run := first.Checks[0].RequestID
	if c := second.Checks[0]; !c.Reused || c.RequestID != run {
		t.Fatalf("the second land has the check %+v, want the pass of run %s", c, run)
	}
	read := func(l landState) (output string, listed wardapi.PublicCheckRun) {
		reader := h.Token(token.ScopeLandsRead, h.Repo)
		var list wardapi.PublicCheckRunList
		if _, raw := p.Do("GET", "/v1/lands/"+l.ID+"/checks", reader, nil, nil); json.Unmarshal(raw, &list) != nil || len(list.Items) != 1 {
			t.Fatalf("runs = %s", raw)
		}
		code, raw := p.Do("GET", "/v1/lands/"+l.ID+"/checks/"+run+"/output", reader, nil, nil)
		if (code == http.StatusOK) != list.Items[0].OutputAvailable {
			t.Errorf("output = %d, run = %+v", code, list.Items[0])
		}
		if code != http.StatusOK {
			return "", list.Items[0]
		}
		return string(raw), list.Items[0]
	}
	if out, _ := read(first); out != "ran for feature/lib" {
		t.Errorf("output of the land that ran the check = %q", out)
	}
	if out, _ := read(second); out != "" {
		t.Errorf("output of a reused pass with no opt-in = %q", out)
	}
	p.Stop()
	o.Env["WARD_PUBLIC_LANDS"] = strings.Replace(entry, `}]`, `,"unlanded_outputs":true}]`, 1)
	p = h.startWard(o)
	_, ran := read(first)
	if out, reused := read(second); out != "ran for feature/lib" || reused.ClosedAt == "" || reused != ran {
		t.Errorf("output of a reused pass = %q, run %+v, want the run %+v", out, reused, ran)
	}
}
