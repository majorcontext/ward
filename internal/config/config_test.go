package config

import (
	"encoding/base64"
	"os"
	"path/filepath"

	"go.majorcontext.com/motte/signing"
	"go.majorcontext.com/ward/internal/keytest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseRequired(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ in, err string }{
		"a list":              {`[{"repo":"r","ref":"main","checks":["review"]}]`, ""},
		"a prefix":            {`[{"repo":"r","ref":"release/*","checks":["review"]}]`, ""},
		"empty":               {`[]`, ""},
		"null":                {`null`, "not null"},
		"not json":            {`main`, "must be a JSON list"},
		"unknown field":       {`[{"repo":"r","ref":"main","checks":["a"],"x":1}]`, "must be a JSON list"},
		"data after the list": {`[] []`, "data follows"},
		"no repo":             {`[{"ref":"main","checks":["a"]}]`, "each entry needs"},
		"bad ref":             {`[{"repo":"r","ref":"a*b","checks":["a"]}]`, "each entry needs"},
		"no checks":           {`[{"repo":"r","ref":"main","checks":[]}]`, "each entry needs"},
		"bad name":            {`[{"repo":"r","ref":"main","checks":["Review"]}]`, "check name"},
	} {
		_, err := parseRequired([]byte(c.in))
		if c.err == "" && err != nil || c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)) {
			t.Errorf("%s: err = %v, want %q", name, err, c.err)
		}
	}
}

func TestParsePublicLands(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		`[{"repo":"r","refs":["main"],"checks":["unit"]},{"repo":"q","refs":["main"]}]`: "",
		`[]`:    "",
		`null`:  "not null",
		`[] []`: "data follows",
		`[{"repo":"r","refs":["main"],"branch":true}]`:               "must be a JSON list",
		`[{"refs":["main"]}]`:                                        "each entry needs",
		`[{"repo":"r","refs":[]}]`:                                   "each entry needs",
		`[{"repo":"r","refs":["main"]},{"repo":"r","refs":["dev"]}]`: "each entry needs",
		`[{"repo":"r","refs":["release/*"]}]`:                        "name of one ref",
		`[{"repo":"r","refs":["main"],"checks":["Unit"]}]`:           "check name",
		`[{"repo":"r","refs":["main"],"checks":["unit"],"outputs":["unit"],"unlanded_outputs":true}]`: "",
		`[{"repo":"r","refs":["main"],"checks":["unit"],"outputs":["guard"]}]`:                        "not in checks",
	} {
		_, err := parsePublicLands([]byte(in))
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v, want %q", in, err, want)
		}
	}
}

func TestLoadReadsOnlyMLDSA65KeysOfAnAcceptedGeneration(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	good, _ := signing.Generate()
	pemText, _ := good.PEM()
	goodFile := filepath.Join(dir, "good.key")
	if err := os.WriteFile(goodFile, pemText, 0o600); err != nil {
		t.Fatal(err)
	}
	short := `[{"kid":"old","key":"` + base64.StdEncoding.EncodeToString(make([]byte, 32)) + `"}]`
	entry := `[{"kid":"old","key":"` + good.Public().String() + `","scopes":["read"]}]`
	const notKey = "key \"old\" is not the standard base64 of a 1952-byte ML-DSA-65 public key; make one with `motte keygen`"
	for _, c := range []struct {
		key, trusted, accept, wd1, err string
		n                              int
	}{
		{keytest.WriteEd25519PEM(t, filepath.Join(dir, "ed.key")), "", "", "", "WARD_MOTTE_KEY_FILE: not an ML-DSA-65 private key in PKCS#8 PEM; make one with `ward keygen`", 0},
		{goodFile, short, "", "", "WARD_TRUSTED_KEYS: " + notKey, 0},
		{goodFile, "", "", entry, "", 1},
		{goodFile, entry + " []", "", "", "WARD_TRUSTED_KEYS: data after the list", 0},
		{goodFile, entry + "]", "", "", "WARD_TRUSTED_KEYS: data after the list", 0},
		{goodFile, strings.TrimSuffix(entry, "]") + "," + entry[1:], "", "", `WARD_TRUSTED_KEYS: the kid "old" is in the list two times`, 0},
		{goodFile, "", "1", short, "WARD_TRUSTED_KEYS_WD1: " + notKey, 0},
		{goodFile, "", "0", entry, "", 0},
		{goodFile, "", "0", short, "", 0},
		{goodFile, "", "1", strings.Replace(entry, `"read"`, `"lands:read"`, 1), `WARD_TRUSTED_KEYS_WD1: key "old" has the scope lands:read, which only a wd2 token can have`, 0},
		{goodFile, strings.Replace(entry, `"read"`, `"lands:read"`, 1), "", "", "", 0},
		{goodFile, "", "1", strings.Replace(entry, `"read"`, `"land:reserved"`, 1), `WARD_TRUSTED_KEYS_WD1: key "old" has the scope land:reserved, which only a wd2 token can have`, 0},
		{goodFile, strings.Replace(entry, `"read"`, `"land:reserved"`, 1), "", "", "", 0},
		{goodFile, "", "2", entry, "WARD_ACCEPT_WD1 must be 0 or 1", 0},
	} {
		env := map[string]string{"WARD_DATA_DIR": dir, "WARD_MOTTE_URL": "http://m", "WARD_MOTTE_KID": "k", "WARD_MOTTE_KEY_FILE": c.key, "WARD_TRUSTED_KEYS": c.trusted, "WARD_ACCEPT_WD1": c.accept, "WARD_TRUSTED_KEYS_WD1": c.wd1}
		cfg, err := Load(func(k string) string { return env[k] })
		if c.err == "" && err != nil || c.err != "" && (err == nil || err.Error() != c.err) || len(cfg.TrustedKeysWD1) != c.n {
			t.Errorf("err = %v and %d wd1 keys, want %q and %d", err, len(cfg.TrustedKeysWD1), c.err, c.n)
		}
	}
}

func TestParseWaivers(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		in            string
		active, ended int
		err           string
	}{
		"a waiver":            {`[{"repo":"r","ref":"main","checks":["review"],"until":"2026-12-07T20:00:00Z"}]`, 1, 0, ""},
		"exactly 24 hours":    {`[{"repo":"r","ref":"main","checks":["review"],"until":"2026-12-08T12:00:00Z"}]`, 1, 0, ""},
		"an ended waiver":     {`[{"repo":"r","ref":"release/*","checks":["review"],"until":"2026-12-07T11:00:00+00:00"}]`, 0, 1, ""},
		"more than 24 hours":  {`[{"repo":"r","ref":"main","checks":["review"],"until":"2026-12-08T12:00:01Z"}]`, 0, 0, "at most 24 hours"},
		"not RFC 3339":        {`[{"repo":"r","ref":"main","checks":["review"],"until":"tomorrow"}]`, 0, 0, "RFC 3339"},
		"no until":            {`[{"repo":"r","ref":"main","checks":["review"]}]`, 0, 0, "RFC 3339"},
		"unknown field":       {`[{"repo":"r","ref":"main","checks":["a"],"until":"2026-12-07T20:00:00Z","x":1}]`, 0, 0, "must be a JSON list"},
		"no checks":           {`[{"repo":"r","ref":"main","checks":[],"until":"2026-12-07T20:00:00Z"}]`, 0, 0, "each entry needs"},
		"bad name":            {`[{"repo":"r","ref":"main","checks":["Review"],"until":"2026-12-07T20:00:00Z"}]`, 0, 0, "check name"},
		"null":                {`null`, 0, 0, "not null"},
		"data after the list": {`[] []`, 0, 0, "data follows"},
	} {
		active, ended, err := parseWaivers([]byte(c.in), now)
		if c.err == "" && err != nil || c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)) || len(active) != c.active || len(ended) != c.ended {
			t.Errorf("%s: %d active, %d ended, err = %v; want %d, %d, %q", name, len(active), len(ended), err, c.active, c.ended, c.err)
		}
	}
}

func TestReservedPathsAreAListOfRepoRefAndPaths(t *testing.T) {
	t.Parallel()
	bad := []string{`null`, `[{"repo":"r","ref":"main","paths":[]}]`, `[{"repo":"","ref":"main","paths":["a"]}]`, `[{"repo":"r","ref":"a b","paths":["a"]}]`, `[{"repo":"r","ref":"main","paths":["/a"]}]`,
		`[{"repo":"r","ref":"main","paths":["a/../b"]}]`, `[{"repo":"r","ref":"main","paths":["."]}]`, `[{"repo":"r","ref":"main","paths":["ops/*"]}]`, `[{"repo":"r","ref":"main","paths":["a"],"x":1}]`, `[{"repo":"r","ref":"main","paths":["a"]}] x`}
	for _, raw := range append(bad, `[{"repo":"r","ref":"main","paths":[".ward","deploy/prod.json"]},{"repo":"r","ref":"release/*","paths":["a"]}]`) {
		if got, err := parseReserved([]byte(raw)); (err != nil) != slices.Contains(bad, raw) || err == nil && len(got) != 2 {
			t.Errorf("%s = %v, %v", raw, got, err)
		}
	}
}
