package config

import (
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"

	"github.com/majorcontext/motte/signing"
	"github.com/majorcontext/ward/internal/keytest"
	"strings"
	"testing"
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
	good, err := signing.Generate()
	if err != nil {
		t.Fatal(err)
	}
	pemText, _ := good.PEM()
	goodFile := filepath.Join(dir, "good.key")
	seedFile := filepath.Join(dir, "seed.key")
	seed := base64.StdEncoding.EncodeToString(make([]byte, 32))
	if err := errors.Join(os.WriteFile(goodFile, pemText, 0o600), os.WriteFile(seedFile, []byte(seed), 0o600)); err != nil {
		t.Fatal(err)
	}
	const keyErr = "WARD_MOTTE_KEY_FILE: not an ML-DSA-65 private key in PKCS#8 PEM; make one with `ward keygen`"
	for name, c := range map[string]struct{ key, trusted, err string }{
		"an Ed25519 key file":       {keytest.WriteEd25519PEM(t, filepath.Join(dir, "ed.key")), "", keyErr},
		"a seed key file":           {seedFile, "", keyErr},
		"a 32-byte raw trusted key": {goodFile, `[{"kid":"old","key":"` + seed + `"}]`, "WARD_TRUSTED_KEYS: key \"old\" is not the standard base64 of a 1952-byte ML-DSA-65 public key; make one with `motte keygen`"},
	} {
		env := map[string]string{"WARD_DATA_DIR": dir, "WARD_MOTTE_URL": "http://m", "WARD_MOTTE_KID": "k", "WARD_MOTTE_KEY_FILE": c.key, "WARD_TRUSTED_KEYS": c.trusted}
		if _, err := Load(func(k string) string { return env[k] }); err == nil || err.Error() != c.err {
			t.Errorf("%s: err = %v, want %q", name, err, c.err)
		}
	}
}
