// Package config reads the configuration of ward from the environment.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go.majorcontext.com/motte/signing"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.majorcontext.com/motte/meta"

	"go.majorcontext.com/ward/internal/check"
	"go.majorcontext.com/ward/internal/home"
	"go.majorcontext.com/ward/internal/identity/oidc"
	"go.majorcontext.com/ward/internal/land"
	"go.majorcontext.com/ward/internal/mirror"
	"go.majorcontext.com/ward/internal/token"
)

const (
	minSecret = 16
	maxSecret = 256
)

// Config is the configuration of the service.
type Config struct {
	Listen      string
	StateFile   string
	Mirror      mirror.Config
	Land        land.Config
	Runners     []check.Runner
	TrustedKeys []token.Key
	// TrustedKeysWD1 holds the keys of wd1 tokens; it is empty when WARD_ACCEPT_WD1 is 0.
	TrustedKeysWD1 []token.Key
	OIDC           *oidc.Config
	// Audience is the public URL of this ward that a token of another server must name.
	Audience string
	// Homes holds the wards of other servers by the name of the server; empty passes no land on.
	Homes map[string]home.Ward
	// PublicLands holds what the scope lands:read may see, by repository.
	PublicLands map[string]land.Public
	// OutputDir and OutputBudget are the directory of the outputs of checks and the most bytes in it.
	OutputDir    string
	OutputBudget int64
	TLSCert      string
	TLSKey       string
	OTLP         bool
}

// Load reads the configuration from getenv. It refuses a value that the specification calls an error.
func Load(getenv func(string) string) (Config, error) {
	c := Config{Listen: ":8080", OTLP: getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != ""}
	if v := getenv("WARD_LISTEN"); v != "" {
		c.Listen = v
	}
	for _, name := range []string{"WARD_DATA_DIR", "WARD_MOTTE_URL", "WARD_MOTTE_KID", "WARD_MOTTE_KEY_FILE"} {
		if getenv(name) == "" {
			return c, fmt.Errorf("%s is required", name)
		}
	}
	var err error
	if c.Mirror.DataDir, err = filepath.Abs(getenv("WARD_DATA_DIR")); err != nil {
		return c, fmt.Errorf("WARD_DATA_DIR: %w", err)
	}
	c.StateFile = filepath.Join(c.Mirror.DataDir, "state.db")
	c.OutputDir = filepath.Join(c.Mirror.DataDir, "logs")
	if v := getenv("WARD_STATE_FILE"); v != "" {
		if c.StateFile, err = filepath.Abs(v); err != nil {
			return c, fmt.Errorf("WARD_STATE_FILE: %w", err)
		}
	}
	key, err := ReadPrivateKey(getenv("WARD_MOTTE_KEY_FILE"))
	if err != nil {
		return c, fmt.Errorf("WARD_MOTTE_KEY_FILE: %w", err)
	}
	c.Mirror.Motte = mirror.MotteConfig{URL: getenv("WARD_MOTTE_URL"), Kid: getenv("WARD_MOTTE_KID"), Key: key}
	c.Land = land.Config{URL: c.Mirror.Motte.URL, Kid: c.Mirror.Motte.Kid, Key: key}
	if v := getenv("WARD_LAND_REFS"); v != "" {
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); !validRefPattern(p) {
				return c, errors.New("WARD_LAND_REFS must be a comma-separated list of ref names or prefixes that end in *")
			}
			c.Land.Refs = append(c.Land.Refs, p)
		}
	}
	if raw := getenv("WARD_REQUIRED_CHECKS"); raw != "" {
		if c.Land.Required, err = parseRequired([]byte(raw)); err != nil {
			return c, fmt.Errorf("WARD_REQUIRED_CHECKS: %w", err)
		}
	}
	if raw := getenv("WARD_RESERVED_PATHS"); raw != "" {
		if c.Land.Reserved, err = parseReserved([]byte(raw)); err != nil {
			return c, fmt.Errorf("WARD_RESERVED_PATHS: %w", err)
		}
	}
	if raw := getenv("WARD_WAIVED_CHECKS"); raw != "" {
		active, ended, err := parseWaivers([]byte(raw), time.Now())
		if err != nil {
			return c, fmt.Errorf("WARD_WAIVED_CHECKS: %w", err)
		}
		c.Land.Waivers = append(active, ended...)
	}
	if raw := getenv("WARD_PUBLIC_LANDS"); raw != "" {
		if c.PublicLands, err = parsePublicLands([]byte(raw)); err != nil {
			return c, fmt.Errorf("WARD_PUBLIC_LANDS: %w", err)
		}
	}
	if v := getenv("WARD_GITHUB_API_URL"); v != "" {
		if u, err := url.Parse(v); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return c, errors.New("WARD_GITHUB_API_URL must be an http or https URL")
		}
		c.Mirror.GitHubAPI = v
	}
	if c.TrustedKeys, err = parseTrustedKeys(getenv("WARD_TRUSTED_KEYS")); err != nil {
		return c, fmt.Errorf("WARD_TRUSTED_KEYS: %w", err)
	}
	if err := c.loadWD1(getenv); err != nil {
		return c, err
	}
	if c.OIDC, err = loadOIDC(getenv); err != nil {
		return c, err
	}
	if c.Audience = getenv("WARD_AUDIENCE"); c.Audience != "" && !serverURL(c.Audience) {
		return c, errors.New("WARD_AUDIENCE must be an https URL, or an http URL of a loopback address, with no user, query or fragment")
	}
	if c.Homes, err = parseHomes(getenv("WARD_HOMES")); err != nil {
		return c, fmt.Errorf("WARD_HOMES: %w", err)
	}
	c.TLSCert, c.TLSKey = getenv("WARD_TLS_CERT"), getenv("WARD_TLS_KEY")
	if (c.TLSCert == "") != (c.TLSKey == "") {
		return c, errors.New("WARD_TLS_CERT and WARD_TLS_KEY go together")
	}
	if raw := getenv("WARD_MIRRORS"); raw != "" {
		if c.Mirror.Mirrors, err = mirror.ParseEntries([]byte(raw)); err != nil {
			return c, fmt.Errorf("WARD_MIRRORS: %w", err)
		}
	}
	if raw := getenv("WARD_RUNNERS"); raw != "" {
		if c.Runners, err = check.ParseRunners([]byte(raw)); err != nil {
			return c, fmt.Errorf("WARD_RUNNERS: %w", err)
		}
	}
	if err := c.loadMirrorEnv(getenv); err != nil {
		return c, err
	}
	return c, nil
}

func (c *Config) loadMirrorEnv(getenv func(string) string) error {
	switch c.Mirror.Events = mirror.EventSource(getenv("WARD_MIRROR_EVENTS")); c.Mirror.Events {
	case "":
		c.Mirror.Events = mirror.EventsSubscription
	case mirror.EventsSubscription, mirror.EventsPoll:
	default:
		return errors.New("WARD_MIRROR_EVENTS must be subscription or poll")
	}
	if len(c.Mirror.Mirrors) > 0 && c.Mirror.Events == mirror.EventsSubscription {
		if getenv("WARD_PUBLIC_URL") == "" || getenv("WARD_HOOK_SECRET_FILE") == "" {
			return errors.New("WARD_PUBLIC_URL and WARD_HOOK_SECRET_FILE are required when a mirror is configured and WARD_MIRROR_EVENTS is subscription")
		}
		c.Mirror.PublicURL = strings.TrimRight(getenv("WARD_PUBLIC_URL"), "/")
		raw, err := os.ReadFile(getenv("WARD_HOOK_SECRET_FILE"))
		if err != nil {
			return errors.New("WARD_HOOK_SECRET_FILE is unreadable")
		}
		c.Mirror.HookSecret = bytes.TrimRight(raw, "\r\n")
		if n := len(c.Mirror.HookSecret); n < minSecret || n > maxSecret {
			return fmt.Errorf("WARD_HOOK_SECRET_FILE must hold %d to %d bytes", minSecret, maxSecret)
		}
	}
	if v := getenv("WARD_CLONE_DISK_BUDGET"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			return errors.New("WARD_CLONE_DISK_BUDGET must be a positive number of bytes")
		}
		c.Mirror.DiskBudget = n
	}
	c.OutputBudget = 1 << 30
	if v := getenv("WARD_CHECK_OUTPUT_BUDGET"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			return errors.New("WARD_CHECK_OUTPUT_BUDGET must be a positive number of bytes")
		}
		c.OutputBudget = n
	}
	if v := getenv("WARD_CLONE_IDLE_TTL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return errors.New("WARD_CLONE_IDLE_TTL must be a positive Go duration")
		}
		c.Mirror.IdleTTL = d
	}
	if v := getenv("WARD_DIFF_MAX_ENTRIES"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return errors.New("WARD_DIFF_MAX_ENTRIES must be a positive number")
		}
		c.Land.DiffEntries = n
	}
	if v := getenv("WARD_LAND_MAX_OPEN"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return errors.New("WARD_LAND_MAX_OPEN must be a positive number")
		}
		c.Land.MaxOpen = n
	}
	if v := getenv("WARD_SEED_MAX_OBJECTS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return errors.New("WARD_SEED_MAX_OBJECTS must be a positive number")
		}
		c.Mirror.SeedMaxObjects = n
	}
	if v := getenv("WARD_SEED_MAX_BYTES"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			return errors.New("WARD_SEED_MAX_BYTES must be a positive number of bytes")
		}
		c.Mirror.SeedMaxBytes = n
	}
	if v := getenv("WARD_SEED_MAX_INFLATED_BYTES"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			return errors.New("WARD_SEED_MAX_INFLATED_BYTES must be a positive number of bytes")
		}
		c.Mirror.SeedMaxInflated = n
	}
	return nil
}

// homeName is the rule of motte for the name of another server, so each name that motte gives can be configured here.
var homeName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)

func parseHomes(raw string) (map[string]home.Ward, error) {
	if raw == "" {
		return nil, nil
	}
	var entries map[string]struct {
		URL     string `json:"url"`
		Kid     string `json:"kid"`
		KeyFile string `json:"key_file"`
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&entries) != nil || dec.Decode(new(json.RawMessage)) != io.EOF {
		return nil, errors.New("the value must be a JSON object from the name of a server to url, kid and key_file")
	}
	homes := make(map[string]home.Ward, len(entries))
	for name, e := range entries {
		if !homeName.MatchString(name) {
			return nil, fmt.Errorf("the name %q must be at most 32 lowercase letters, digits and inner hyphens", name)
		}
		if !serverURL(e.URL) {
			return nil, fmt.Errorf("%s: url must be an https URL, or an http URL of a loopback address, with no user, query or fragment", name)
		}
		key, err := ReadPrivateKey(e.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("%s: key_file: %w", name, err)
		}
		if want := signing.KeyID(meta.ServerKidPrefix, key.Public()); e.Kid != want {
			return nil, fmt.Errorf("%s: kid is %q, and the key of key_file has the kid %q", name, e.Kid, want)
		}
		homes[name] = home.Ward{URL: e.URL, Kid: e.Kid, Key: key}
	}
	return homes, nil
}

// serverURL reports whether v is the public URL of a server. Grants and lands go there, so http is for loopback alone.
func serverURL(v string) bool {
	u, err := url.Parse(v)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.ContainsAny(v, "?#") {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	return u.Scheme == "https" || u.Scheme == "http" && ip != nil && ip.IsLoopback()
}

// ReadPrivateKey reads a private key file: a PKCS#8 PEM block of an ML-DSA-65 key.
func ReadPrivateKey(path string) (*signing.Private, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("unreadable")
	}
	key, err := signing.ParsePrivate(string(raw))
	if err != nil {
		return nil, errors.New("not an ML-DSA-65 private key in PKCS#8 PEM; make one with `ward keygen`")
	}
	return key, nil
}

func validRefPattern(p string) bool {
	return p != "" && !strings.ContainsAny(p, " \t") && (!strings.Contains(p, "*") || strings.Count(p, "*") == 1 && strings.HasSuffix(p, "*"))
}

// parseRequired reads the JSON list of required checks: [{"repo","ref","checks"}].
func parseRequired(raw []byte) ([]land.Requirement, error) {
	var out []land.Requirement
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("must be a JSON list of {repo, ref, checks}: %w", err)
	}
	if out == nil {
		return nil, errors.New("must be a JSON list, not null")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("data follows the list")
	}
	for _, r := range out {
		if r.Repo == "" || !validRefPattern(r.Ref) || len(r.Checks) == 0 {
			return nil, errors.New("each entry needs a repo, a ref (a ref name or a prefix that ends in *) and a non-empty list of checks")
		}
		for _, n := range r.Checks {
			if !check.ValidName(n) {
				return nil, fmt.Errorf("check name %q must be 1 to 40 characters of a-z 0-9 -", n)
			}
		}
	}
	return out, nil
}

func parseReserved(raw []byte) ([]land.Reservation, error) {
	var out []land.Reservation
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("must be a JSON list of {repo, ref, paths}: %w", err)
	}
	if out == nil {
		return nil, errors.New("must be a JSON list, not null")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("data follows the list")
	}
	for _, r := range out {
		if r.Repo == "" || !validRefPattern(r.Ref) || len(r.Paths) == 0 || slices.ContainsFunc(r.Paths, func(p string) bool { return p == "." || !fs.ValidPath(p) || strings.Contains(p, "*") }) {
			return nil, errors.New("each entry needs a repo, a ref (a ref name or a prefix that ends in *) and a non-empty list of paths from the root of the repository, such as \"dir\" or \"dir/file\"")
		}
	}
	return out, nil
}

// parsePublicLands reads the JSON list of what the scope lands:read may see.
func parsePublicLands(raw []byte) (map[string]land.Public, error) {
	var in []land.Public
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return nil, fmt.Errorf("must be a JSON list of {repo, refs, checks, outputs, unlanded_outputs}: %w", err)
	}
	if in == nil {
		return nil, errors.New("must be a JSON list, not null")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("data follows the list")
	}
	out := make(map[string]land.Public, len(in))
	for _, p := range in {
		if _, again := out[p.Repo]; again || p.Repo == "" || len(p.Refs) == 0 {
			return nil, errors.New("each entry needs a repo that no other entry has and a non-empty list of refs")
		}
		for _, r := range p.Refs {
			if !land.ValidRef(r) {
				return nil, fmt.Errorf("ref %q must be the name of one ref", r)
			}
		}
		for _, n := range p.Checks {
			if !check.ValidName(n) {
				return nil, fmt.Errorf("check name %q must be 1 to 40 characters of a-z 0-9 -", n)
			}
		}
		for _, n := range p.Outputs {
			if !slices.Contains(p.Checks, n) {
				return nil, fmt.Errorf("outputs names the check %q, which is not in checks", n)
			}
		}
		out[p.Repo] = p
	}
	return out, nil
}

// MaxWaiver is the longest time from the start of ward to the end of a waiver, so a forgotten waiver ends within a day.
const MaxWaiver = 24 * time.Hour

func parseWaivers(raw []byte, now time.Time) (active, ended []land.Waiver, err error) {
	var in []struct {
		Repo   string   `json:"repo"`
		Ref    string   `json:"ref"`
		Checks []string `json:"checks"`
		Until  string   `json:"until"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return nil, nil, fmt.Errorf("must be a JSON list of {repo, ref, checks, until}: %w", err)
	}
	if in == nil {
		return nil, nil, errors.New("must be a JSON list, not null")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, nil, errors.New("data follows the list")
	}
	for _, r := range in {
		if r.Repo == "" || !validRefPattern(r.Ref) || len(r.Checks) == 0 {
			return nil, nil, errors.New("each entry needs a repo, a ref (a ref name or a prefix that ends in *) and a non-empty list of checks")
		}
		for _, n := range r.Checks {
			if !check.ValidName(n) {
				return nil, nil, fmt.Errorf("check name %q must be 1 to 40 characters of a-z 0-9 -", n)
			}
		}
		until, err := time.Parse(time.RFC3339, r.Until)
		if err != nil {
			return nil, nil, fmt.Errorf("until %q must be an RFC 3339 time", r.Until)
		}
		if until.Sub(now) > MaxWaiver {
			return nil, nil, fmt.Errorf("until %s must be at most 24 hours after the start", r.Until)
		}
		w := land.Waiver{Repo: r.Repo, Ref: r.Ref, Checks: r.Checks, Until: until}
		if until.After(now) {
			active = append(active, w)
		} else {
			ended = append(ended, w)
		}
	}
	return active, ended, nil
}

func (c *Config) loadWD1(getenv func(string) string) error {
	switch getenv("WARD_ACCEPT_WD1") {
	case "", "1":
		keys, err := parseTrustedKeys(getenv("WARD_TRUSTED_KEYS_WD1"))
		if err != nil {
			return fmt.Errorf("WARD_TRUSTED_KEYS_WD1: %w", err)
		}
		for _, k := range keys {
			for _, s := range []token.Scope{token.ScopeLandsRead, token.ScopeLandReserved} {
				if slices.Contains(k.Scopes, s) {
					return fmt.Errorf("WARD_TRUSTED_KEYS_WD1: key %q has the scope %s, which only a wd2 token can have", k.Kid, s)
				}
			}
		}
		c.TrustedKeysWD1 = keys
	case "0":
	default:
		return errors.New("WARD_ACCEPT_WD1 must be 0 or 1")
	}
	return nil
}

func parseTrustedKeys(raw string) ([]token.Key, error) {
	if raw == "" {
		return nil, nil
	}
	var in []struct {
		Kid    string   `json:"kid"`
		Key    string   `json:"key"`
		Scopes []string `json:"scopes"`
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("data after the list")
	}
	keys := make([]token.Key, 0, len(in))
	for _, k := range in {
		if slices.ContainsFunc(keys, func(o token.Key) bool { return o.Kid == k.Kid }) {
			return nil, fmt.Errorf("the kid %q is in the list two times", k.Kid)
		}
		pub, err := signing.ParsePublic(k.Key)
		if k.Kid == "" || err != nil {
			return nil, fmt.Errorf("key %q is not the standard base64 of a 1952-byte ML-DSA-65 public key; make one with `motte keygen`", k.Kid)
		}
		tk := token.Key{Kid: k.Kid, Public: pub}
		for _, s := range k.Scopes {
			if s != string(token.ScopeRead) && s != string(token.ScopeOperator) && s != string(token.ScopeLand) && s != string(token.ScopeCheck) && s != string(token.ScopeRunner) && s != string(token.ScopeLandsRead) && s != string(token.ScopeLandReserved) {
				return nil, fmt.Errorf("key %q has the unknown scope %q", k.Kid, s)
			}
			tk.Scopes = append(tk.Scopes, token.Scope(s))
		}
		keys = append(keys, tk)
	}
	return keys, nil
}

func loadOIDC(getenv func(string) string) (*oidc.Config, error) {
	issuer := getenv("WARD_OIDC_ISSUER")
	if issuer == "" {
		for _, k := range []string{"AUDIENCE", "RULES", "KEYS_URL", "HEADER", "CLAIM", "REPO_CLAIM", "ALGS"} {
			if getenv("WARD_OIDC_"+k) != "" {
				return nil, errors.New("WARD_OIDC_* variables need WARD_OIDC_ISSUER")
			}
		}
		return nil, nil
	}
	cfg := &oidc.Config{Issuer: issuer, Audience: getenv("WARD_OIDC_AUDIENCE"), KeysURL: getenv("WARD_OIDC_KEYS_URL"),
		Header: getenv("WARD_OIDC_HEADER"), Claim: getenv("WARD_OIDC_CLAIM"), RepoClaim: getenv("WARD_OIDC_REPO_CLAIM")}
	if algs := getenv("WARD_OIDC_ALGS"); algs != "" {
		cfg.Algs = strings.Split(algs, ",")
	}
	dec := json.NewDecoder(strings.NewReader(getenv("WARD_OIDC_RULES")))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg.Rules); err != nil || len(cfg.Rules) == 0 {
		return nil, fmt.Errorf("WARD_OIDC_RULES must be a non-empty JSON list of {\"principals\",\"repos\"}: %v", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("WARD_OIDC_RULES: data follows the list")
	}
	if _, err := oidc.New(*cfg); err != nil {
		return nil, fmt.Errorf("WARD_OIDC_*: %w", err)
	}
	return cfg, nil
}
