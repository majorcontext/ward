package view

import (
	"errors"
	"strings"
	"testing"
)

func TestParseRefusesATreeThatIsNotCanonical(t *testing.T) {
	t.Parallel()
	id := strings.Repeat("i", 20)
	for name, c := range map[string]struct {
		heads string
		ok    bool
	}{
		"canonical":                {"100644 a.b,40000 a,100755 a0,120000 l,160000 m", true},
		"empty":                    {"", true},
		"an empty name":            {"40000 ,40000 z", false},
		"a name with a slash":      {"40000 a/b", false},
		"a name with a NUL":        {"40000 a\x00b", false},
		"a dot":                    {"40000 .", false},
		"two dots":                 {"40000 ..", false},
		"a name twice":             {"40000 a,40000 a", false},
		"a file and a directory":   {"100644 a,100644 a.b,40000 a", false},
		"a padded mode":            {"040000 a", false},
		"a mode with other bits":   {"40755 a", false},
		"a group-writable file":    {"100664 a", false},
		"no mode":                  {"a", false},
		"a directory as a file":    {"40000 a,100644 a.b", false},
		"names in the wrong order": {"40000 b,40000 a", false},
	} {
		raw := ""
		for _, h := range strings.FieldsFunc(c.heads, func(r rune) bool { return r == ',' }) {
			raw += h + "\x00" + id
		}
		if es, err := parse([]byte(raw)); (err == nil) != c.ok || !c.ok && (!errors.Is(err, ErrNotCanonical) || es != nil) {
			t.Errorf("%s: %v, %v", name, es, err)
		}
	}
	if _, err := parse([]byte("40000 a\x00" + id[1:])); !errors.Is(err, ErrNotCanonical) {
		t.Errorf("a short ID: %v", err)
	}
}
