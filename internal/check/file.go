// Package check holds the required checks of a ref, the results that a runner posts, and the delivery of check requests.
package check

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/tailscale/hujson"
	"go.majorcontext.com/ward/runnerproto"
)

const (
	// FilePath is the check file at the tip of a target ref.
	FilePath       = ".ward/checks.json"
	defaultTimeout = 1800
	maxTimeout     = 3600
	maxFileBytes   = 64 << 10
	maxChecks      = 64
	maxTotal       = 12 * 3600
	// maxFileDepth leaves room above the 4 levels of a valid file.
	maxFileDepth = 16
	// maxInputBytes is the longest path that Linux opens by name.
	maxInputBytes = 4095
)

var nameRE = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)

// ValidName reports whether name is a valid name of a check.
func ValidName(name string) bool { return nameRE.MatchString(name) }

// Check is one required check. The runner runs Run at the root of the tree.
type Check = runnerproto.Check

// Required keeps Inputs out of the check that a runner gets and out of its hash, because the tree of a request already holds
// only the inputs.
type Required struct {
	Check
	Inputs []string `json:"inputs,omitempty"`
}

type File struct {
	Checks    []Required
	Unchecked []string
}

type rawCheck struct {
	Name           string          `json:"name"`
	Run            []*string       `json:"run"`
	TimeoutSeconds json.RawMessage `json:"timeout_seconds"`
	Key            json.RawMessage `json:"key"`
	Egress         json.RawMessage `json:"egress"`
	Inputs         json.RawMessage `json:"inputs"`
}

const (
	// KeyChange is the value of the key of a check whose result belongs to the base tree and the tree of a change.
	KeyChange = "change"
	KeyDiff   = "diff"
)

// ResultKey gives a diff check without a diff ID the change key, so it never reuses a pass of another change.
func ResultKey(c Check, tree, baseTree, diffID string) (keyTree, keyBase string) {
	switch {
	case c.Key == KeyDiff && diffID != "":
		return "diff:" + diffID, ""
	case c.Key == KeyChange || c.Key == KeyDiff:
		return tree, baseTree
	}
	return tree, ""
}

// isNull reports whether raw is the JSON literal null.
func isNull(raw json.RawMessage) bool { return string(bytes.TrimSpace(raw)) == "null" }

// ParseFile is Parse, the limits for the number of the checks and their total time, and the refusal of a control character.
func ParseFile(data []byte) (File, error) {
	// The look comes first: Parse writes spaces over the comments of data, and its error can quote the text.
	// A carriage return with no line feed after it puts the text that follows over the start of the line.
	hidden := bytes.IndexFunc(bytes.ReplaceAll(data, []byte("\r\n"), []byte(" \n")), func(r rune) bool {
		return unicode.IsControl(r) && !strings.ContainsRune("\t\n", r) || unicode.Is(unicode.Bidi_Control, r)
	})
	if hidden >= 0 {
		return File{}, fmt.Errorf("%s has a control character at byte %d, and a diff or a terminal may not show the text after it", FilePath, hidden)
	}
	f, err := Parse(data)
	if err != nil {
		return File{}, err
	}
	total := 0
	for _, c := range f.Checks {
		total += c.TimeoutSeconds
	}
	switch {
	case len(f.Checks) > maxChecks:
		return File{}, fmt.Errorf("%s has %d checks, and the limit is %d", FilePath, len(f.Checks), maxChecks)
	case total > maxTotal:
		return File{}, fmt.Errorf("%s: timeout_seconds of all checks add up to %d, and the limit is %d", FilePath, total, maxTotal)
	}
	return f, nil
}

// Parse decodes and checks the content of a check file, except the limits that only ParseFile applies: a ref whose file is
// over one of them must still judge the change that repairs it. The file is HuJSON: it standardizes to JSON, and then the
// strict decode runs. It rejects an unknown field and every null, so that a file of the wrong shape never passes as an
// empty or a valid list.
func Parse(data []byte) (File, error) {
	if len(data) > maxFileBytes {
		return File{}, fmt.Errorf("%s is larger than %d bytes", FilePath, maxFileBytes)
	}
	if tooDeep(data) {
		return File{}, fmt.Errorf("%s has more than %d levels of lists and objects", FilePath, maxFileDepth)
	}
	data, err := hujson.Standardize(data)
	if err != nil {
		return File{}, fmt.Errorf("%s does not parse: %w", FilePath, err)
	}
	var in struct {
		Checks    json.RawMessage `json:"checks"`
		Unchecked json.RawMessage `json:"unchecked"`
	}
	if isNull(data) {
		return File{}, fmt.Errorf("%s does not parse: the file is null", FilePath)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return File{}, fmt.Errorf("%s does not parse: %w", FilePath, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return File{}, fmt.Errorf("%s does not parse: data follows the object", FilePath)
	}
	var entries []json.RawMessage
	if in.Checks != nil {
		if isNull(in.Checks) {
			return File{}, fmt.Errorf("%s does not parse: checks is null", FilePath)
		}
		if err := json.Unmarshal(in.Checks, &entries); err != nil {
			return File{}, fmt.Errorf("%s does not parse: checks must be a list", FilePath)
		}
	}
	var unchecked []string
	if in.Unchecked != nil {
		if err := json.Unmarshal(in.Unchecked, &unchecked); err != nil || isNull(in.Unchecked) || slices.ContainsFunc(unchecked, func(d string) bool { return d == "." || strings.Contains(d, "/") || !fs.ValidPath(d) }) {
			return File{}, fmt.Errorf("%s: unchecked must be a list of names of top-level directories", FilePath)
		}
	}
	seen := map[string]bool{}
	out := make([]Required, 0, len(entries))
	for _, raw := range entries {
		c, err := parseCheck(raw)
		if err != nil {
			return File{}, err
		}
		if seen[c.Name] {
			return File{}, fmt.Errorf("check %q: name repeats", c.Name)
		}
		seen[c.Name] = true
		out = append(out, c)
	}
	return File{out, unchecked}, nil
}

// tooDeep reports whether HuJSON data opens more than maxFileDepth lists and objects at one time. It reads text and
// comments as the parser does, so a bracket in one does not count.
func tooDeep(data []byte) bool {
	depth := 0
	for i := 0; i < len(data); i++ {
		switch data[i] {
		case '"':
			for i++; i < len(data) && data[i] != '"'; i++ {
				if data[i] == '\\' {
					i++
				}
			}
		case '/':
			end := "\n"
			if rest := data[i:]; bytes.HasPrefix(rest, []byte("/*")) {
				end = "*/"
			} else if !bytes.HasPrefix(rest, []byte("//")) {
				return false
			}
			n := bytes.Index(data[i+2:], []byte(end))
			if n < 0 {
				return false
			}
			i += 1 + n + len(end)
		case '[', '{':
			if depth++; depth > maxFileDepth {
				return true
			}
		case ']', '}':
			depth--
		}
	}
	return false
}

func parseCheck(raw json.RawMessage) (Required, error) {
	var c rawCheck
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if isNull(raw) || dec.Decode(&c) != nil {
		return Required{}, fmt.Errorf("%s does not parse: a check must be an object with name, run, timeout_seconds, key, egress and inputs", FilePath)
	}
	run := make([]string, 0, len(c.Run))
	for _, r := range c.Run {
		if r == nil {
			return Required{}, fmt.Errorf("check %q: run must be a non-empty list of strings", c.Name)
		}
		run = append(run, *r)
	}
	timeout := defaultTimeout
	if c.TimeoutSeconds != nil {
		if err := json.Unmarshal(c.TimeoutSeconds, &timeout); err != nil || isNull(c.TimeoutSeconds) {
			return Required{}, fmt.Errorf("check %q: timeout_seconds must be 1 to %d", c.Name, maxTimeout)
		}
	}
	key := ""
	if c.Key != nil {
		var k string
		if err := json.Unmarshal(c.Key, &k); err != nil || k != "tree" && k != KeyChange && k != KeyDiff {
			return Required{}, fmt.Errorf("check %q: key must be \"tree\", \"change\" or \"diff\"", c.Name)
		}
		if k != "tree" {
			key = k
		}
	}
	egress := false
	if c.Egress != nil {
		if err := json.Unmarshal(c.Egress, &egress); err != nil || isNull(c.Egress) {
			return Required{}, fmt.Errorf("check %q: egress must be true or false", c.Name)
		}
	}
	var inputs []string
	if c.Inputs != nil {
		if err := json.Unmarshal(c.Inputs, &inputs); err != nil || len(inputs) == 0 || slices.ContainsFunc(inputs, func(p string) bool { return p == "." || !fs.ValidPath(p) }) {
			return Required{}, fmt.Errorf("check %q: inputs must be a non-empty list of paths from the root of the repository, such as \"dir\" or \"dir/file\"", c.Name)
		}
		if slices.ContainsFunc(inputs, func(p string) bool { return len(p) > maxInputBytes }) {
			return Required{}, fmt.Errorf("check %q: inputs has a path of more than %d bytes", c.Name, maxInputBytes)
		}
	}
	switch {
	case !nameRE.MatchString(c.Name):
		return Required{}, fmt.Errorf("check %q: name must be 1 to 40 characters of a-z 0-9 -", c.Name)
	case len(run) == 0:
		return Required{}, fmt.Errorf("check %q: run must be a non-empty list of strings", c.Name)
	case timeout < 1 || timeout > maxTimeout:
		return Required{}, fmt.Errorf("check %q: timeout_seconds must be 1 to %d", c.Name, maxTimeout)
	}
	return Required{Check{Name: c.Name, Run: run, TimeoutSeconds: timeout, Key: key, Egress: egress}, inputs}, nil
}

// ErrNoRunner means that no runner is configured for the repository.
var ErrNoRunner = errors.New("check: no runner for the repository")
