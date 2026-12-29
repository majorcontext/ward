package runner

import (
	"io"
	"strings"
	"testing"
)

func TestTailStartsAtAFullLineWhenItDroppedOne(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", 300) + "\n"
	for in, want := range map[string]string{"a\nb\n": "a\nb\n", "\x1b[31m" + long: long, "\x1b[31mred\n" + long[4:]: long[4:], "50%\r" + long[2:]: long[2:], "red" + long[:299] + "\nend\n": long[:296] + "\nend\n"} {
		out := &tail{max: 301}
		if _, _ = io.WriteString(out, in); out.String() != want {
			t.Errorf("%q: %q, want %q", in, out, want)
		}
	}
}
