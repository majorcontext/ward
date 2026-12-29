package plaintext_test

import (
	"testing"

	"go.majorcontext.com/ward/internal/plaintext"
)

func TestClean(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"a\tb\nc é 日本\n":                    "a\tb\nc é 日本\n",
		"\x1b[1;31mFAIL\x1b[0m x":           "FAIL x",
		"\x1b]0;title\x07a\x1b]8;;u\x1b\\b": "ab",
		"\x1b[2J\x1b[Hok\x1bc":              "ok",
		"10%\r20%\r\ndone":                  "10%\n20%\ndone",
		"a\x00b\x08c\x7fd\u009b31me\x1b":    "abcd31me",
		"x\u202eab\u2066c":                  "xabc",
		"\xff\x1b[\xffm":                    "\uFFFD[\uFFFDm",
		"\x1b\x1b[31m[31mnested":            "[31mnested",
		"\x1b]no end of a title\nnext line": "]no end of a title\nnext line",
	} {
		if got := plaintext.Clean(in); got != want {
			t.Errorf("Clean(%q) = %q, want %q", in, got, want)
		}
	}
}
