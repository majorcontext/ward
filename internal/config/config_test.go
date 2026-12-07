package config

import (
	"encoding/base64"
	"os"
	"path/filepath"

	"github.com/majorcontext/motte/signing"
	"github.com/majorcontext/ward/internal/keytest"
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

func TestLoadRefusesAKeyThatIsNotMLDSA65(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	good, _ := signing.Generate()
	pemText, _ := good.PEM()
	goodFile := filepath.Join(dir, "good.key")
	if err := os.WriteFile(goodFile, pemText, 0o600); err != nil {
		t.Fatal(err)
	}
	raw := base64.StdEncoding.EncodeToString(make([]byte, 32))
	for _, c := range []struct{ key, trusted, err string }{
		{keytest.WriteEd25519PEM(t, filepath.Join(dir, "ed.key")), "", "WARD_MOTTE_KEY_FILE: not an ML-DSA-65 private key in PKCS#8 PEM; make one with `ward keygen`"},
		{goodFile, `[{"kid":"old","key":"` + raw + `"}]`, "WARD_TRUSTED_KEYS: key \"old\" is not the standard base64 of a 1952-byte ML-DSA-65 public key; make one with `motte keygen`"},
	} {
		env := map[string]string{"WARD_DATA_DIR": dir, "WARD_MOTTE_URL": "http://m", "WARD_MOTTE_KID": "k", "WARD_MOTTE_KEY_FILE": c.key, "WARD_TRUSTED_KEYS": c.trusted}
		if _, err := Load(func(k string) string { return env[k] }); err == nil || err.Error() != c.err {
			t.Errorf("err = %v, want %q", err, c.err)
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
