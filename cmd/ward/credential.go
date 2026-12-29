package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"go.majorcontext.com/motte/grant"
	registry "go.majorcontext.com/motte/identity/devicekey"
	"go.majorcontext.com/motte/signing"
	"go.majorcontext.com/motte/signing/external"

	"go.majorcontext.com/ward/internal/config"
	"go.majorcontext.com/ward/internal/devicelogin"
	"go.majorcontext.com/ward/internal/token"
)

// noKeyExit is the exit code of `motte-key pub` when `motte-key init` never ran, and of no other failure.
const noKeyExit = 3

// credentialSource sets the credential of one request. The command asks it again for each request, so that a source that
// signs never keeps a token.
type credentialSource interface {
	authorize(h http.Header) error
}

type bearerToken string

func (t bearerToken) authorize(h http.Header) error {
	h.Set("Authorization", "Bearer "+string(t))
	return nil
}

// proxyIdentity sends no credential: the proxy that WARD_ACCESS_TOKEN opens proves the identity.
type proxyIdentity struct{}

func (proxyIdentity) authorize(http.Header) error { return nil }

type signingKey struct {
	signer token.Signer
	claims token.Claims
	now    func() time.Time
}

func (k signingKey) authorize(h http.Header) error {
	c := k.claims
	c.Exp = k.now().Add(grant.ShortLife).Unix()
	tok, err := k.signer.Mint(c)
	if err != nil {
		return err
	}
	if k.now().Unix() >= c.Exp {
		return errors.New("the signer took longer than the token lives")
	}
	return bearerToken(tok).authorize(h)
}

type delegatedKey struct {
	signingKey
	delegation string
}

func (k delegatedKey) authorize(h http.Header) error {
	h.Set(registry.DelegationHeader, k.delegation)
	return k.signingKey.authorize(h)
}

// registered reports whether the source signs with a device key or an agent key, which may not list lands.
func registered(s credentialSource) bool {
	if _, ok := s.(delegatedKey); ok {
		return true
	}
	k, ok := s.(signingKey)
	return ok && strings.HasPrefix(k.signer.Kid, "dk_")
}

// machine is what the computer offers without configuration: the command of its signer and the file of the saved login.
// Either is empty when there is none.
type machine struct {
	signer []string
	login  string
	stderr io.Writer
}

func thisMachine(goos string, lookPath func(string) (string, error)) machine {
	m := machine{stderr: os.Stderr}
	if goos == "darwin" {
		if path, err := lookPath("motte-key"); err == nil {
			m.signer = []string{path}
		}
	}
	m.login, _ = devicelogin.DefaultPath("ward")
	return m
}

// selectCredential returns the first source that is configured, for a token of scope for repo. An error in it is
// reported, so that a command never acts as somebody else than its configuration names.
func selectCredential(getenv func(string) string, m machine, scope token.Scope, repo string, now func() time.Time) (credentialSource, error) {
	sign := func(kid string, key signing.Signer) signingKey {
		return signingKey{token.Signer{Kid: kid, Key: key}, token.Claims{Scope: scope, Repo: repo}, now}
	}
	if tok := getenv("WARD_TOKEN"); tok != "" {
		return bearerToken(tok), nil
	}
	if path := getenv("WARD_KEY_FILE"); path != "" {
		if getenv("WARD_KID") == "" {
			return nil, errors.New("WARD_KEY_FILE needs WARD_KID")
		}
		key, err := config.ReadPrivateKey(path)
		if err != nil {
			return nil, fmt.Errorf("WARD_KEY_FILE: %w", err)
		}
		return sign(getenv("WARD_KID"), key), nil
	}
	// A registered key may hold the scope land alone.
	if scope == token.ScopeLand {
		if key, delegation, err := agentKey(getenv); err != nil {
			return nil, err
		} else if key != nil {
			return delegatedKey{sign(signing.KeyID("ak_", key.Public()), key), delegation}, nil
		}
		if key, err := deviceKey(getenv, m); err != nil {
			return nil, err
		} else if key != nil {
			return sign(signing.KeyID("dk_", key.Public()), key), nil
		}
	}
	switch t, err := devicelogin.Load(m.login, now()); {
	case err == nil:
		return bearerToken(t.Value), nil
	case !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, devicelogin.ErrExpired):
		return nil, fmt.Errorf("ward login: %w", err)
	}
	if getenv("WARD_ACCESS_TOKEN") != "" {
		return proxyIdentity{}, nil
	}
	return nil, errors.New("set WARD_TOKEN, or WARD_KEY_FILE and WARD_KID, or for a land WARD_AGENT_KEY_FILE and WARD_DELEGATION_FILE or WARD_SIGNER, or WARD_ACCESS_TOKEN, or run ward login")
}

func agentKey(getenv func(string) string) (*signing.Private, string, error) {
	keyFile, delegationFile := getenv("WARD_AGENT_KEY_FILE"), getenv("WARD_DELEGATION_FILE")
	switch {
	case keyFile == "" && delegationFile == "":
		return nil, "", nil
	case delegationFile == "":
		return nil, "", errors.New("WARD_AGENT_KEY_FILE needs WARD_DELEGATION_FILE")
	case keyFile == "":
		return nil, "", errors.New("WARD_DELEGATION_FILE needs WARD_AGENT_KEY_FILE")
	}
	key, err := config.ReadPrivateKey(keyFile)
	if err != nil {
		return nil, "", fmt.Errorf("WARD_AGENT_KEY_FILE: %w", err)
	}
	raw, err := os.ReadFile(delegationFile)
	if err != nil {
		return nil, "", errors.New("WARD_DELEGATION_FILE: unreadable")
	}
	text := strings.TrimSpace(string(raw))
	if d, _, _, err := grant.ParseDelegation(text); err != nil || d.AgentKid != signing.KeyID("ak_", key.Public()) {
		return nil, "", errors.New("WARD_DELEGATION_FILE: not a delegation for the key of WARD_AGENT_KEY_FILE")
	}
	return key, text, nil
}

// deviceKey returns the signer of the command WARD_SIGNER, else of m, or none when that of m holds no key.
func deviceKey(getenv func(string) string, m machine) (signing.Signer, error) {
	command := strings.Fields(getenv("WARD_SIGNER"))
	configured := len(command) > 0
	if !configured {
		command = m.signer
	}
	if len(command) == 0 {
		return nil, nil
	}
	var said bytes.Buffer
	s := &external.Signer{Command: command, Stderr: &said}
	_, err := s.PublicKey()
	var exit *exec.ExitError
	if !configured && errors.As(err, &exit) && exit.ExitCode() == noKeyExit {
		return nil, nil
	}
	if m.stderr != nil {
		_, _ = said.WriteTo(m.stderr)
	}
	if err != nil {
		return nil, fmt.Errorf("WARD_SIGNER: %w", err)
	}
	s.Stderr = m.stderr
	return s, nil
}

type caller struct {
	edge   http.Header
	source credentialSource
}

func newCaller(getenv func(string) string, scope token.Scope, repo string, now func() time.Time) (caller, error) {
	source, err := selectCredential(getenv, thisMachine(runtime.GOOS, exec.LookPath), scope, repo, now)
	if err != nil {
		return caller{}, err
	}
	edge, err := edgeHeaders(getenv("WARD_HEADERS_FILE"))
	if err != nil {
		return caller{}, fmt.Errorf("WARD_HEADERS_FILE: %w", err)
	}
	if name, value := accessHeader(getenv); value != "" {
		edge.Set(name, value)
	}
	return caller{edge, source}, nil
}

func (c caller) authorize(h http.Header) error {
	maps.Copy(h, c.edge)
	h.Set("Content-Type", "application/json")
	return c.source.authorize(h)
}

func edgeHeaders(path string) (http.Header, error) {
	if path == "" {
		return http.Header{}, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("unreadable")
	}
	defer f.Close()
	h, err := parseHeaders(f)
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"Authorization", registry.DelegationHeader} {
		if _, set := h[name]; set {
			return nil, fmt.Errorf("the file may not set %s", name)
		}
	}
	return h, nil
}

// parseHeaders reads one "Name: value" header for each non-blank line, as motte reads MOTTE_VFS_HEADERS_FILE. The values
// are secrets, so an error names the line alone.
func parseHeaders(r io.Reader) (http.Header, error) {
	h := http.Header{}
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		name, value, ok := strings.Cut(line, ":")
		if name = strings.TrimSpace(name); !ok || name == "" {
			return nil, fmt.Errorf("line %d is not Name: value", n)
		}
		h.Add(name, strings.TrimSpace(value))
	}
	return h, sc.Err()
}
