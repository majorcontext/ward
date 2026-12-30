package runner

import (
	"io"
	"strings"
	"testing"
)

func TestTailStartsAtAFullLineWhenItDroppedOne(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", 300) + "\n"
	for in, want := range map[string]string{"a\nb\n": "a\nb\n", "\x1b[31m" + long: long, "\x1b[31mred\n" + long[4:]: long[4:], "50%\r" + long[2:]: long[2:], "red\r\n" + long[4:]: long[4:], "red" + long[:299] + "\nend\n": long[:296] + "\nend\n"} {
		out := &tail{max: 301}
		if _, _ = io.WriteString(out, in); out.String() != want {
			t.Errorf("%q: %q, want %q", in, out, want)
		}
	}
}

func TestTailKeepsACompleteLineThatFits(t *testing.T) {
	t.Parallel()
	const want = "ERROR\nend\n"
	for _, prefix := range []string{"old\n", "old\r", "old\r\n", strings.Repeat("old\n", 4)} {
		out := &tail{max: len(want)}
		_, _ = io.WriteString(out, prefix+want)
		text, omitted, lines := out.end(len(want))
		if string(text) != want || omitted != int64(len(prefix)) || lines != int64(strings.Count(prefix, "\n")) {
			t.Errorf("after %q: %q, omitted %d bytes and %d lines", prefix, text, omitted, lines)
		}
	}
}

func TestTailCountsWhatItLeavesOut(t *testing.T) {
	t.Parallel()
	out, all := &tail{max: 1000}, strings.Repeat("0123456\n", 5000)
	for i := 0; i < len(all); i += 7 {
		_, _ = io.WriteString(out, all[i:min(i+7, len(all))])
	}
	for _, n := range []int{100, 1000, 9000} {
		text, omitted, lines := out.end(n)
		if len(text) == 0 || len(text) > min(n, 1000) || string(text) != all[omitted:] || lines != int64(strings.Count(all[:omitted], "\n")) || text[0] != '0' {
			t.Errorf("end(%d) = %d bytes after %d bytes and %d lines", n, len(text), omitted, lines)
		}
	}
}
