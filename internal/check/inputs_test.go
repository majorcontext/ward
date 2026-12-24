package check_test

import (
	"slices"
	"strings"
	"testing"

	"go.majorcontext.com/ward/internal/check"
)

func TestBringsEgressSeesOnlyAnEgressCommandThatHasNotLanded(t *testing.T) {
	t.Parallel()
	plain := check.Required{Check: check.Check{Name: "a", Run: []string{"x"}}}
	net := check.Required{Check: check.Check{Name: "net", Run: []string{"x"}, Egress: true}}
	other := check.Required{Check: check.Check{Name: "net", Run: []string{"y"}, Egress: true}}
	type file = []check.Required
	for name, c := range map[string]struct {
		landed, file file
		want         bool
	}{
		"a new check":            {file{plain}, file{plain, net}, true},
		"another command":        {file{net}, file{other}, true},
		"the landed command":     {file{net}, file{plain, net}, false},
		"a check with no egress": {file{net}, file{plain}, false},
	} {
		if got := check.BringsEgress(c.landed, c.file); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

func TestOnlyAnInputOrUncheckedCoversADirectory(t *testing.T) {
	t.Parallel()
	f := check.File{Checks: []check.Required{{Inputs: []string{"app", "services/api", "li"}}, {}}, Unchecked: []string{"docs"}}
	for dirs, want := range map[string]string{".ward app docs": "", "app services": "services", "lib": "lib", ".github": ".github"} {
		if got, found := f.Uncovered(strings.Fields(dirs)); got != want || found != (want != "") {
			t.Errorf("%s: %q, want %q", dirs, got, want)
		}
	}
}

func TestJudgingAddsChecksAndInputsOfAChangeAndRemovesNone(t *testing.T) {
	t.Parallel()
	parse := func(file string) []check.Required {
		var out []check.Required
		for _, line := range strings.Split(file, ";") {
			f := strings.Fields(line)
			if len(f) == 0 {
				continue
			}
			c := check.Required{Check: check.Check{Name: f[0], Run: []string{f[1]}, Egress: strings.HasPrefix(f[1], "net")}}
			if f[2] != "-" {
				c.Inputs = strings.Split(f[2], ",")
			}
			out = append(out, c)
		}
		return out
	}
	for name, c := range map[string]struct{ tip, left, want string }{
		"no inputs in either file":              {"a 1 -", "a 2 -; b 1 -", "a 1 -"},
		"a change adds a check":                 {"a 1 x", "a 1 x; b 1 -", "a 1 x; b 1 -"},
		"a change drops a check":                {"a 1 x; b 1 y", "a 1 x", "a 1 x; b 1 y"},
		"a change drops the only inputs":        {"a 1 x", "", "a 1 x"},
		"a change adds an input":                {"a 1 x", "a 2 x,y", "a 1 x,y"},
		"a change drops an input":               {"a 1 x,y", "a 2 x", "a 1 x,y,x; a 2 x"},
		"a change widens a file to a directory": {"a 1 x/f", "a 1 x", "a 1 x"},
		"a change narrows and gets egress":      {"a 1 x,y", "a net x", "a 1 x,y,x; a 1 x"},
		"a change narrows an egress check":      {"a net x,y", "a net2 x", "a net x,y,x; a net x"},
		"a change adds an egress check":         {"a 1 x", "a 1 x; b net x", "a 1 x"},
		"a change goes from whole to inputs":    {"a 1 -", "a 2 x", "a 1 -; a 2 x"},
		"a change goes from inputs to whole":    {"a 1 x", "a 2 -", "a 1 -"},
	} {
		show := func(cs []check.Required) string {
			var out []string
			for _, c := range cs {
				in := strings.Join(c.Inputs, ",")
				if in == "" {
					in = "-"
				}
				out = append(out, c.Name+" "+c.Run[0]+" "+in)
			}
			return strings.Join(out, "; ")
		}
		tip := parse(c.tip)
		before := slices.Clone(tip)
		if got := show(check.Judging(tip, parse(c.left))); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
		if show(tip) != show(before) {
			t.Errorf("%s: the tip file changed to %q", name, show(tip))
		}
	}
}
