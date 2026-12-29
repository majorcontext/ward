package check

import (
	"path"
	"slices"
	"strings"
)

func MatchInputs(inputs []string, path string) (inside, above bool) {
	for _, in := range inputs {
		inside = inside || path == in || strings.HasPrefix(path, in+"/")
		above = above || strings.HasPrefix(in, path+"/")
	}
	return inside, above
}

func narrow(c Required) bool { return len(c.Inputs) > 0 }

func (f File) HasInputs() bool { return slices.ContainsFunc(f.Checks, narrow) }

// Uncovered gives the first directory that is not covered. A check without inputs covers none, because it would hide each project
// that nobody gave a check.
func (f File) Uncovered(dirs []string) (dir string, found bool) {
	covered := map[string]bool{path.Dir(FilePath): true}
	for _, d := range f.Unchecked {
		covered[d] = true
	}
	for _, c := range f.Checks {
		for _, in := range c.Inputs {
			covered[in] = true
		}
	}
	for _, d := range dirs {
		if !covered[d] {
			return d, true
		}
	}
	return "", false
}

func BringsEgress(landed, file []Required) bool {
	return slices.ContainsFunc(file, func(c Required) bool {
		return c.Egress && !slices.ContainsFunc(landed, func(l Required) bool { return l.Hash() == c.Hash() })
	})
}

// Judging also judges a check whose inputs a change narrows as left has it, so the change that drops a needed input fails, and
// not the next land. No command that a change brings runs with egress before the change lands, because egress reaches the
// credentials of a proxy.
func Judging(tip, left []Required) []Required {
	if !slices.ContainsFunc(tip, narrow) && !slices.ContainsFunc(left, narrow) {
		return tip
	}
	named := func(cs []Required, name string) int {
		return slices.IndexFunc(cs, func(c Required) bool { return c.Name == name })
	}
	var out []Required
	for _, c := range tip {
		i := named(left, c.Name)
		if i < 0 {
			out = append(out, c)
			continue
		}
		after := left[i]
		dropped := func(p string) bool { inside, _ := MatchInputs(after.Inputs, p); return !inside }
		narrowed := narrow(after) && (!narrow(c) || slices.ContainsFunc(c.Inputs, dropped))
		switch {
		case !narrowed:
			c.Inputs = after.Inputs
		case narrow(c):
			c.Inputs = slices.Concat(c.Inputs, after.Inputs)
		}
		if after.Egress {
			after.Check = c.Check
		}
		if out = append(out, c); narrowed {
			out = append(out, after)
		}
	}
	for _, c := range left {
		if named(tip, c.Name) < 0 && !c.Egress {
			out = append(out, c)
		}
	}
	return out
}
