package check_test

import (
	"fmt"
	"strings"
	"testing"

	"go.majorcontext.com/ward/internal/check"
)

func TestParseFile(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a", 41)
	tests := []struct {
		name, in, wantErr string
		wantTimeout       int
	}{
		{"default timeout", `{"checks":[{"name":"unit","run":["go","test"]}]}`, "", 1800},
		{"explicit timeout", `{"checks":[{"name":"unit","run":["x"],"timeout_seconds":3600}]}`, "", 3600},
		{"no checks", `{"checks":[]}`, "", 0},
		{"unknown field", `{"checks":[],"extra":1}`, "does not parse", 0},
		{"unknown check field", `{"checks":[{"name":"a","run":["x"],"env":{}}]}`, "does not parse", 0},
		{"not json", `checks`, "does not parse", 0},
		{"data after the object", `{"checks":[]} {}`, "does not parse", 0},
		{"the file is null", `null`, "does not parse", 0},
		{"checks is null", `{"checks":null}`, "does not parse", 0},
		{"a null check", `{"checks":[null]}`, "does not parse", 0},
		{"a check that is no object", `{"checks":[1]}`, "does not parse", 0},
		{"checks is no list", `{"checks":{}}`, "does not parse", 0},
		{"a null in run", `{"checks":[{"name":"a","run":["x",null]}]}`, "run must be", 0},
		{"a number in run", `{"checks":[{"name":"a","run":[1]}]}`, "does not parse", 0},
		{"a null timeout", `{"checks":[{"name":"a","run":["x"],"timeout_seconds":null}]}`, "timeout_seconds", 0},
		{"comments and trailing commas", "// the checks\n{\n\t/* one */ \"checks\": [\n\t\t{\"name\": \"unit\", \"run\": [\"make\", \"test\",], \"timeout_seconds\": 60,}, // last\n\t],\n}\n", "", 60},
		{"a block comment does not hide trailing text", `{"checks":[]} /* c */ x`, "does not parse", 0},
		{"a line comment does not hide trailing text", "{\"checks\":[]} // c\nx", "does not parse", 0},
		{"an unterminated block comment", `{"checks":[]} /* c`, "does not parse", 0},
		{"a missing comma", `{"checks":[{"name":"a" "run":["x"]}]}`, "does not parse", 0},
		{"text after the object", `{"checks":[]} garbage`, "does not parse", 0},
		{"a closing brace after the object", `{"checks":[]}}`, "does not parse", 0},
		{"white space after the object", "{\"checks\":[]}\n\n", "", 0},
		{"name charset", `{"checks":[{"name":"Unit","run":["x"]}]}`, "name must be", 0},
		{"name length", `{"checks":[{"name":"` + long + `","run":["x"]}]}`, "name must be", 0},
		{"name repeats", `{"checks":[{"name":"a","run":["x"]},{"name":"a","run":["y"]}]}`, "name repeats", 0},
		{"empty run", `{"checks":[{"name":"a","run":[]}]}`, "run must be", 0},
		{"unknown key", `{"checks":[{"name":"a","run":["x"],"key":"branch"}]}`, "key must be", 0},
		{"null key", `{"checks":[{"name":"a","run":["x"],"key":null}]}`, "key must be", 0},
		{"egress that is not a boolean", `{"checks":[{"name":"a","run":["x"],"egress":"yes"}]}`, "egress must be", 0},
		{"null egress", `{"checks":[{"name":"a","run":["x"],"egress":null}]}`, "egress must be", 0},
		{"empty inputs", `{"checks":[{"name":"a","run":["x"],"inputs":[]}]}`, "inputs must be", 0},
		{"null inputs", `{"checks":[{"name":"a","run":["x"],"inputs":null}]}`, "inputs must be", 0},
		{"null input", `{"checks":[{"name":"a","run":["x"],"inputs":["b",null]}]}`, "inputs must be", 0},
		{"input that leaves the tree", `{"checks":[{"name":"a","run":["x"],"inputs":["../b"]}]}`, "inputs must be", 0},
		{"input at the length limit", `{"checks":[{"name":"a","run":["x"],"inputs":["` + strings.Repeat("a/", 2047) + `a"]}]}`, "", 1800},
		{"input over the length limit", `{"checks":[{"name":"a","run":["x"],"inputs":["b","` + strings.Repeat("a/", 2047) + `aa"]}]}`, "path of more than 4095 bytes", 0},
		{"input with a final slash", `{"checks":[{"name":"a","run":["x"],"inputs":["b/"]}]}`, "inputs must be", 0},
		{"unchecked", `{"checks":[],"unchecked":["docs"]}`, "", 0},
		{"null unchecked", `{"checks":[],"unchecked":null}`, "unchecked must be", 0},
		{"null in unchecked", `{"checks":[],"unchecked":[null]}`, "unchecked must be", 0},
		{"unchecked below the top level", `{"checks":[],"unchecked":["a/b"]}`, "unchecked must be", 0},
		{"at the size limit", `{"checks":[]}` + strings.Repeat(" ", 64<<10-13), "", 0},
		{"over the size limit", `{"checks":[]}` + strings.Repeat(" ", 64<<10-12), "larger than 65536 bytes", 0},
		{"nested lists", strings.Repeat("[", 17), "more than 16 levels", 0},
		{"nested objects after a comment", "/* \" */ // \"\n" + strings.Repeat(`{"a":`, 17), "more than 16 levels", 0},
		{"brackets in text and comments", `{"checks":[{"name":"a","run":["\"` + strings.Repeat("[{", 20) + `"]}]} // ` + strings.Repeat("[", 20) + "\n/* " + strings.Repeat("{", 20) + " */", "", 1800},
		{"at the number limit", `{"checks":[` + many(64, 675) + `]}`, "", 675},
		{"over the number limit", `{"checks":[` + many(65, 1) + `]}`, "has 65 checks, and the limit is 64", 0},
		{"at the total time limit", `{"checks":[` + many(12, 3600) + `]}`, "", 3600},
		{"over the total time limit", `{"checks":[` + many(12, 3600) + `,{"name":"b","run":["x"],"timeout_seconds":1}]}`, "add up to 43201, and the limit is 43200", 0},
		{"tab, line feed and carriage return", "{\t\"checks\":[]}\r\n", "", 0},
		{"a carriage return alone", "{\"checks\":[]} //a\r\n//b\rc\n", "control character at byte 22", 0},
		{"an escape in a file with a fault", "{\"checks\":[\x1b[2K", "control character at byte 11", 0},
		{"a zero byte in a comment", "{\"checks\":[]} // \x00\n", "control character at byte 17", 0},
		{"an escape in a comment", "/* \x1b[2K */{\"checks\":[]}", "control character at byte 3", 0},
		{"a direction mark in a text", "{\"checks\":[{\"name\":\"a\",\"run\":[\"\u202e\"]}]}", "control character at byte 31", 0},
		{"timeout zero", `{"checks":[{"name":"a","run":["x"],"timeout_seconds":0}]}`, "timeout_seconds", 0},
		{"timeout too long", `{"checks":[{"name":"a","run":["x"],"timeout_seconds":3601}]}`, "timeout_seconds", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := check.ParseFile([]byte(tt.in))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := got.Checks; len(got) > 0 && got[0].TimeoutSeconds != tt.wantTimeout {
				t.Fatalf("timeout = %d, want %d", got[0].TimeoutSeconds, tt.wantTimeout)
			}
		})
	}
}

func many(n, timeout int) string {
	var cs []string
	for i := range n {
		cs = append(cs, fmt.Sprintf(`{"name":"a-%d","run":["x"],"timeout_seconds":%d}`, i, timeout))
	}
	return strings.Join(cs, ",")
}

func TestHashIsTheSHA256OfTheCompactObject(t *testing.T) {
	t.Parallel()
	c := check.Check{Name: "unit", Run: []string{"go", "test", "./..."}, TimeoutSeconds: 1800}
	const want = "e96efb8644b30bf8e97e4c69568e7c64b00173d095c4e85942f0e210a4b561a6"
	if got := c.Hash(); got != want {
		t.Fatalf("hash = %q, want %q", got, want)
	}
}

func TestHuJSONFileHasTheChecksAndTheHashOfItsPlainJSONForm(t *testing.T) {
	t.Parallel()
	hu, err := check.ParseFile([]byte("{\n// unit tests\n\"checks\": [{\"name\": \"unit\", /* argv */ \"run\": [\"make\", \"test\",],},],\n}\n"))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := check.ParseFile([]byte(`{"checks":[{"name":"unit","run":["make","test"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if h, p := hu.Checks, plain.Checks; len(h) != 1 || len(p) != 1 || h[0].Hash() != p[0].Hash() || h[0].TimeoutSeconds != 1800 {
		t.Fatalf("hujson %+v, plain %+v", hu, plain)
	}
}

func TestKeyChangesTheHashOnlyWhenItIsChange(t *testing.T) {
	t.Parallel()
	parse := func(key string) check.Check {
		cs, err := check.ParseFile([]byte(`{"checks":[{"name":"a","run":["x"]` + key + `}]}`))
		if err != nil {
			t.Fatal(err)
		}
		return cs.Checks[0].Check
	}
	plain, tree, change, diff := parse(""), parse(`,"key":"tree"`), parse(`,"key":"change"`), parse(`,"key":"diff"`)
	if plain.Hash() != tree.Hash() || plain.Hash() == change.Hash() || diff.Key != check.KeyDiff || diff.Hash() == change.Hash() || diff.Hash() == plain.Hash() {
		t.Fatalf("hashes: no key %s, tree %s, change %s, diff %s %q", plain.Hash(), tree.Hash(), change.Hash(), diff.Hash(), diff.Key)
	}
}

func TestResultKeyOfADiffCheckFallsBackToTheChangeKeyWithoutADiffID(t *testing.T) {
	t.Parallel()
	diff, change, plain := check.Check{Key: check.KeyDiff}, check.Check{Key: check.KeyChange}, check.Check{}
	for _, c := range []struct {
		c                  check.Check
		diffID, tree, base string
	}{
		{diff, "d", "diff:d", ""},
		{diff, "", "t", "b"},
		{change, "d", "t", "b"},
		{plain, "d", "t", ""},
	} {
		if tree, base := check.ResultKey(c.c, "t", "b", c.diffID); tree != c.tree || base != c.base {
			t.Errorf("ResultKey(%q, %q) = %q %q, want %q %q", c.c.Key, c.diffID, tree, base, c.tree, c.base)
		}
	}
}
