// Package check holds the required checks of a ref, the results that a runner posts, and the delivery of check requests.
package check

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"

	"github.com/majorcontext/ward/runnerproto"
	"github.com/tailscale/hujson"
)

const (
	// FilePath is the check file at the tip of a target ref.
	FilePath       = ".ward/checks.json"
	defaultTimeout = 1800
	maxTimeout     = 3600
)

var nameRE = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)

// ValidName reports whether name is a valid name of a check.
func ValidName(name string) bool { return nameRE.MatchString(name) }

// Check is one required check. The runner runs Run at the root of the tree.
type Check = runnerproto.Check

type rawCheck struct {
	Name           string          `json:"name"`
	Run            []*string       `json:"run"`
	TimeoutSeconds json.RawMessage `json:"timeout_seconds"`
	Key            json.RawMessage `json:"key"`
	Egress         json.RawMessage `json:"egress"`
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

// ParseFile decodes and checks the content of a check file. The file is HuJSON: it standardizes to JSON, and then the
// strict decode runs. It rejects an unknown field and every null, so that a file of the wrong shape never passes as an
// empty or a valid list.
func ParseFile(data []byte) ([]Check, error) {
	data, err := hujson.Standardize(data)
	if err != nil {
		return nil, fmt.Errorf("%s does not parse: %w", FilePath, err)
	}
	var in struct {
		Checks json.RawMessage `json:"checks"`
	}
	if isNull(data) {
		return nil, fmt.Errorf("%s does not parse: the file is null", FilePath)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return nil, fmt.Errorf("%s does not parse: %w", FilePath, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("%s does not parse: data follows the object", FilePath)
	}
	var entries []json.RawMessage
	if in.Checks != nil {
		if isNull(in.Checks) {
			return nil, fmt.Errorf("%s does not parse: checks is null", FilePath)
		}
		if err := json.Unmarshal(in.Checks, &entries); err != nil {
			return nil, fmt.Errorf("%s does not parse: checks must be a list", FilePath)
		}
	}
	seen := map[string]bool{}
	out := make([]Check, 0, len(entries))
	for _, raw := range entries {
		c, err := parseCheck(raw)
		if err != nil {
			return nil, err
		}
		if seen[c.Name] {
			return nil, fmt.Errorf("check %q: name repeats", c.Name)
		}
		seen[c.Name] = true
		out = append(out, c)
	}
	return out, nil
}

func parseCheck(raw json.RawMessage) (Check, error) {
	var c rawCheck
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if isNull(raw) || dec.Decode(&c) != nil {
		return Check{}, fmt.Errorf("%s does not parse: a check must be an object with name, run, timeout_seconds, key and egress", FilePath)
	}
	run := make([]string, 0, len(c.Run))
	for _, r := range c.Run {
		if r == nil {
			return Check{}, fmt.Errorf("check %q: run must be a non-empty list of strings", c.Name)
		}
		run = append(run, *r)
	}
	timeout := defaultTimeout
	if c.TimeoutSeconds != nil {
		if err := json.Unmarshal(c.TimeoutSeconds, &timeout); err != nil || isNull(c.TimeoutSeconds) {
			return Check{}, fmt.Errorf("check %q: timeout_seconds must be 1 to %d", c.Name, maxTimeout)
		}
	}
	key := ""
	if c.Key != nil {
		var k string
		if err := json.Unmarshal(c.Key, &k); err != nil || k != "tree" && k != KeyChange && k != KeyDiff {
			return Check{}, fmt.Errorf("check %q: key must be \"tree\", \"change\" or \"diff\"", c.Name)
		}
		if k != "tree" {
			key = k
		}
	}
	egress := false
	if c.Egress != nil {
		if err := json.Unmarshal(c.Egress, &egress); err != nil || isNull(c.Egress) {
			return Check{}, fmt.Errorf("check %q: egress must be true or false", c.Name)
		}
	}
	switch {
	case !nameRE.MatchString(c.Name):
		return Check{}, fmt.Errorf("check %q: name must be 1 to 40 characters of a-z 0-9 -", c.Name)
	case len(run) == 0:
		return Check{}, fmt.Errorf("check %q: run must be a non-empty list of strings", c.Name)
	case timeout < 1 || timeout > maxTimeout:
		return Check{}, fmt.Errorf("check %q: timeout_seconds must be 1 to %d", c.Name, maxTimeout)
	}
	return Check{Name: c.Name, Run: run, TimeoutSeconds: timeout, Key: key, Egress: egress}, nil
}

// ErrNoRunner means that no runner is configured for the repository.
var ErrNoRunner = errors.New("check: no runner for the repository")
