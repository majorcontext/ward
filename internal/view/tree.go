package view

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
)

var ErrNotCanonical = errors.New("not canonical")

type entry struct {
	mode, name string
	id         []byte
}

// parse refuses a tree that git would not write. motte stores such a tree, and readers that differ on what it holds would let a
// directory pass the coverage rule.
func parse(raw []byte) ([]entry, error) {
	var out []entry
	names, last := map[string]bool{}, ""
	for len(raw) > 0 {
		head, rest, ok := bytes.Cut(raw, []byte{0})
		mode, name, named := strings.Cut(string(head), " ")
		if !ok || !named || len(rest) < len(plumbing.Hash{}) {
			return nil, fmt.Errorf("%w: an entry is not complete", ErrNotCanonical)
		}
		sorted := name
		if mode == dirMode {
			sorted += "/"
		}
		switch {
		case !slices.Contains([]string{dirMode, "100644", "100755", "120000", "160000"}, mode):
			return nil, fmt.Errorf("%w: the entry %q has the mode %q", ErrNotCanonical, name, mode)
		case name == "" || name == "." || name == ".." || strings.Contains(name, "/"):
			return nil, fmt.Errorf("%w: %q is not a name of an entry", ErrNotCanonical, name)
		case names[name]:
			return nil, fmt.Errorf("%w: the entry %q repeats", ErrNotCanonical, name)
		case sorted < last:
			return nil, fmt.Errorf("%w: the entry %q is out of order", ErrNotCanonical, name)
		}
		names[name], last = true, sorted
		out = append(out, entry{mode, name, rest[:len(plumbing.Hash{})]})
		raw = rest[len(plumbing.Hash{}):]
	}
	return out, nil
}
