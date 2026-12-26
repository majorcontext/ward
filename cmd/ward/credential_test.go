package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.majorcontext.com/motte/grant"
	"go.majorcontext.com/motte/signing"

	"go.majorcontext.com/ward/internal/config"
	"go.majorcontext.com/ward/internal/devicelogin"
	"go.majorcontext.com/ward/internal/keytest"
	"go.majorcontext.com/ward/internal/token"
	"go.majorcontext.com/ward/internal/wardtest"
)

// signerKeyEnv turns the test binary into an external signer of the key file that it names.
const signerKeyEnv = "WARD_TEST_SIGNER_KEY"

func signerCommand(keyFile string) string {
	return "env " + signerKeyEnv + "=" + keyFile + " " + os.Args[0]
}

func signAsHelper(path string, args []string) int {
	key, err := config.ReadPrivateKey(path)
	if err != nil {
		return 1
	}
	if args[0] == "pub" {
		fmt.Println(key.Public())
		return 0
	}
	msg, _ := io.ReadAll(os.Stdin)
	sig, _ := key.Sign(args[2], msg)
	_, _ = os.Stdout.Write(sig)
	return 0
}

func writeText(t *testing.T, text string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func delegatedAgent(t *testing.T) (*signing.Private, string) {
	t.Helper()
	device, agent := wardtest.MustGenerate(t), wardtest.MustGenerate(t)
	d, err := grant.MintDelegation(device, grant.Delegation{Kid: signing.KeyID("dk_", device.Public()), AgentKey: agent.Public().String(), AgentKid: signing.KeyID("ak_", agent.Public()),
		Principal: "dev@example.test", Scopes: []string{"land"}, Repos: []string{"native:r"}, Iat: 1, Exp: int64(time.Hour / time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	return agent, d
}

func TestTheFirstConfiguredCredentialWinsAndItsErrorIsReported(t *testing.T) {
	t.Parallel()
	now := func() time.Time { return time.Unix(1000, 0) }
	static, device := wardtest.MustGenerate(t), wardtest.MustGenerate(t)
	agent, delegation := delegatedAgent(t)
	keys := map[string]signing.Public{"static": static.Public(), signing.KeyID("dk_", device.Public()): device.Public(), signing.KeyID("ak_", agent.Public()): agent.Public()}
	m := machine{signer: strings.Fields(signerCommand(writeText(t, wardtest.PemOf(t, device)))), login: filepath.Join(t.TempDir(), "login.json")}
	if err := devicelogin.Save(m.login, devicelogin.Token{Value: "saved", Expires: now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"WARD_TOKEN": "given", "WARD_KID": "static", "WARD_KEY_FILE": writeText(t, wardtest.PemOf(t, static)), "WARD_ACCESS_TOKEN": "access",
		"WARD_AGENT_KEY_FILE": writeText(t, wardtest.PemOf(t, agent)), "WARD_DELEGATION_FILE": writeText(t, delegation), "WARD_SIGNER": strings.Join(m.signer, " ")}
	ed25519 := keytest.WriteEd25519PEM(t, filepath.Join(t.TempDir(), "ed.key"))
	exit := func(code string) []string { return []string{"sh", "-c", "echo said " + code + " >&2; exit " + code} }
	var said strings.Builder
	m.stderr = &said
	// Each step changes the configuration that the step before it left.
	for _, c := range []struct {
		set, value string
		signer     []string
		want       string
	}{
		{"", "", m.signer, "given"},
		{"WARD_TOKEN", "", m.signer, "static"},
		{"WARD_KEY_FILE", ed25519, m.signer, "WARD_KEY_FILE: not an ML-DSA-65"},
		{"WARD_KID", "", m.signer, "WARD_KEY_FILE needs WARD_KID"},
		{"WARD_KEY_FILE", "", m.signer, signing.KeyID("ak_", agent.Public())},
		{"WARD_AGENT_KEY_FILE", env["WARD_KEY_FILE"], m.signer, "WARD_DELEGATION_FILE: not a delegation for"},
		{"WARD_AGENT_KEY_FILE", "", m.signer, "WARD_DELEGATION_FILE needs WARD_AGENT_KEY_FILE"},
		{"WARD_AGENT_KEY_FILE", ed25519, m.signer, "WARD_AGENT_KEY_FILE: not an ML-DSA-65"},
		{"WARD_DELEGATION_FILE", "", m.signer, "WARD_AGENT_KEY_FILE needs WARD_DELEGATION_FILE"},
		{"WARD_AGENT_KEY_FILE", "", exit("3"), signing.KeyID("dk_", device.Public())},
		{"WARD_SIGNER", "sh " + writeText(t, "exit 3\n"), m.signer, "WARD_SIGNER: "},
		{"WARD_SIGNER", "", m.signer, signing.KeyID("dk_", device.Public())},
		{"", "", exit("2"), "WARD_SIGNER: "},
		{"", "", exit("3"), "saved"},
		{"", "", nil, "saved"},
	} {
		env[c.set] = c.value
		m.signer = c.signer
		if got := credentialText(env, m, token.ScopeLand, now, keys); !strings.HasPrefix(got, c.want) {
			t.Errorf("%s=%q, signer %q: %s, want %s", c.set, c.value, c.signer, got, c.want)
		}
	}
	if said.String() != "said 2\n" {
		t.Errorf("standard error of the signers = %q, want that of the one that failed", &said)
	}
	env["WARD_SIGNER"] = "false"
	if got := credentialText(env, m, token.ScopeOperator, now, keys); got != "saved" {
		t.Errorf("a signer that only lands, for an operator: %s, want the saved login", got)
	}
	env["WARD_SIGNER"] = ""
	if err := devicelogin.Save(m.login, devicelogin.Token{Value: "saved", Expires: now()}); err != nil {
		t.Fatal(err)
	}
	if got := credentialText(env, m, token.ScopeLand, now, keys); got != "no credential" {
		t.Errorf("an expired login: %s, want the access token alone", got)
	}
	for _, text := range []string{"{", `{"token":"x"}`} {
		m.login = writeText(t, text)
		if got := credentialText(env, m, token.ScopeLand, now, keys); !strings.HasPrefix(got, "ward login: ") {
			t.Errorf("login %s: %s, want its error", text, got)
		}
	}
	m.login = ""
	if got := credentialText(env, m, token.ScopeLand, now, keys); got != "no credential" {
		t.Errorf("access token alone: %s, want no credential", got)
	}
}

// credentialText is the kid of the token that the selected source signs, the text of any other bearer token, or the error.
func credentialText(env map[string]string, m machine, scope token.Scope, now func() time.Time, keys map[string]signing.Public) string {
	src, err := selectCredential(func(k string) string { return env[k] }, m, scope, "native:r", now)
	if err != nil {
		return err.Error()
	}
	h := http.Header{}
	if err := src.authorize(h); err != nil {
		return err.Error()
	}
	if len(h) == 0 {
		return "no credential"
	}
	text := strings.TrimPrefix(h.Get("Authorization"), "Bearer ")
	if c, err := token.VerifyWith(text, now, func(kid string) (token.Key, bool) {
		return token.Key{Public: keys[kid], Scopes: []token.Scope{scope}}, true
	}); err == nil {
		return c.Kid
	}
	return text
}

func TestAHeadersFileErrorNamesNoValue(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]string{"A: b\nhunter2": "line 2", ": hunter2": "line 1", "authorization: hunter2": "Authorization", "motte-delegation: hunter2": "Motte-Delegation"} {
		if _, err := edgeHeaders(writeText(t, text)); err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%q: err = %v, want %s and no value", text, err, want)
		}
	}
}

func TestTheDefaultSignerIsMotteKeyOnMacOSAlone(t *testing.T) {
	t.Parallel()
	find := func(name string) (string, error) { return "/bin/" + name, nil }
	if got := thisMachine("darwin", find).signer; !slices.Equal(got, []string{"/bin/motte-key"}) {
		t.Errorf("signer on macOS = %q, want motte-key of the PATH", got)
	}
	none := func(string) (string, error) { return "", exec.ErrNotFound }
	if mac, linux := thisMachine("darwin", none).signer, thisMachine("linux", find).signer; mac != nil || linux != nil {
		t.Errorf("signer with no motte-key = %q, on Linux = %q, want none", mac, linux)
	}
}
