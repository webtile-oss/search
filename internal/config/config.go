// Package config handles layered configuration, 0600 credentials loading, bounds validation,
// and daemon security-setting fingerprinting for webtile-search.
package config

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/webtile-oss/search/internal/brand"
	"github.com/webtile-oss/search/internal/serr"
)

// EgressMode selects how outbound search requests leave the host.
type EgressMode string

const (
	// EgressDirect dials over the standard host network.
	EgressDirect EgressMode = "direct"
	// EgressWireGuard dials fail-closed through a userspace wireguard-go netstack tunnel.
	EgressWireGuard EgressMode = "wireguard"
)

// TLSProfile selects the Tier B web metasearch TLS/HTTP2 profile (D2: chrome default).
type TLSProfile string

const (
	// TLSProfileChrome impersonates a modern Chrome TLS/H2 fingerprint (D2 default for Tier B).
	TLSProfileChrome TLSProfile = "chrome"
	// TLSProfileFirefox impersonates a modern Firefox TLS/H2 fingerprint.
	TLSProfileFirefox TLSProfile = "firefox"
	// TLSProfileStd uses standard Go net/http TLS without fingerprint impersonation.
	TLSProfileStd TLSProfile = "std"
)

// GitHubTokenSource controls whether ambient GITHUB_TOKEN is opted into (Q6: never automatic).
type GitHubTokenSource string

const (
	// GitHubTokenSourceWebtile uses only WEBTILE_SEARCH_GITHUB_TOKEN or credentials.toml (default).
	GitHubTokenSourceWebtile GitHubTokenSource = "webtile"
	// GitHubTokenSourceEnv additionally opts into reading ambient GITHUB_TOKEN.
	GitHubTokenSourceEnv GitHubTokenSource = "env"
)

// Credentials holds optional API keys and engine tokens loaded from credentials.toml (0600) or env vars.
type Credentials struct {
	GitHubToken      string
	OpenAlexAPIKey   string
	MarginaliaAPIKey string
	StackAppsKey     string
	SearXNGURL       string
	SearXNGURLs      []string
	KagiAPIKey       string
	ExaAPIKey        string
	TavilyAPIKey     string
	BraveAPIKey      string
	SerperAPIKey     string
	ParallelAPIKey   string
	MojeekAPIKey     string
	// Sources tracks non-secret provenance ("credentials.toml", "env", "ambient_env") keyed by engine/credential ID.
	Sources map[string]string
}

// SourceOf returns the provenance label for credential key ("env", "credentials.toml", "ambient_env", or "none").
func (c Credentials) SourceOf(name string) string {
	if c.Sources != nil {
		if s := c.Sources[name]; s != "" {
			return s
		}
	}
	return "none"
}

// HasPaidBYOK reports whether any Tier C paid commercial BYOK API key is configured.
func (c Credentials) HasPaidBYOK() bool {
	return c.KagiAPIKey != "" ||
		c.ExaAPIKey != "" ||
		c.TavilyAPIKey != "" ||
		c.BraveAPIKey != "" ||
		c.SerperAPIKey != "" ||
		c.ParallelAPIKey != "" ||
		c.MojeekAPIKey != ""
}

// EffectiveSearXNGURLs returns the deduplicated, ordered list of configured SearXNG base URLs,
// combining SearXNGURL and SearXNGURLs while preserving backwards compatibility.
func (c Credentials) EffectiveSearXNGURLs() []string {
	seen := make(map[string]bool, 1+len(c.SearXNGURLs))
	var out []string
	add := func(raw string) {
		s := strings.TrimSpace(raw)
		if s == "" {
			return
		}
		key := strings.TrimRight(strings.ToLower(s), "/")
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, s)
	}
	add(c.SearXNGURL)
	for _, u := range c.SearXNGURLs {
		add(u)
	}
	return out
}

// Config holds the full validated runtime configuration for webtile-search.
type Config struct {
	ListenAddr   string
	SocketPath   string
	AuthToken    string
	AllowedHosts []string
	DaemonIdle   time.Duration
	// AutoStarted marks a daemon that a client spawned on demand (serve --auto-started). It is reported in
	// readiness and has no environment variable.
	AutoStarted      bool
	CacheMB          int
	CacheTTLWeb      time.Duration
	CacheTTLVertical time.Duration
	GoMemLimit       string
	MaxWeb           int
	MaxVertical      int
	MaxPerEngine     int
	MaxBodyMB        int
	DNSCacheEntries  int
	TLSProfile       TLSProfile
	AllowPrivate     bool
	Egress           EgressMode
	WGConfigPath     string
	ConfigPath       string
	CredentialsPath  string
	Credentials      Credentials
	MarginaliaPublic bool
	EnableGDELT      bool
	EnableMwmbl      bool
	FeedsPath        string
	EnableFeeds      bool
	FeedsPack        string
	ContactEmail     string
	GitHubTokenSrc   GitHubTokenSource
	SpillDir         string
	SpillMaxBytes    int64
	SpillRetention   time.Duration
	LogLevel         string
	LogQueries       bool
	UpdateCheckEnv   string
}

// Default returns a Config populated with production defaults.
func Default() Config {
	cfgDir, _ := os.UserConfigDir()
	cacheDir, _ := os.UserCacheDir()
	return Config{
		ListenAddr:       brand.DefaultListenAddr,
		SocketPath:       DefaultSocketPath(),
		DaemonIdle:       30 * time.Minute,
		CacheMB:          16,
		CacheTTLWeb:      5 * time.Minute,
		CacheTTLVertical: 15 * time.Minute,
		GoMemLimit:       "256MiB",
		MaxWeb:           12,
		MaxVertical:      16,
		MaxPerEngine:     2,
		MaxBodyMB:        4,
		DNSCacheEntries:  512,
		TLSProfile:       TLSProfileChrome, // Settled owner decision D2.
		AllowPrivate:     false,
		Egress:           EgressDirect,
		WGConfigPath:     safeDirPath(cfgDir, "wg.conf"),
		ConfigPath:       safeDirPath(cfgDir, "config.toml"),
		CredentialsPath:  safeDirPath(cfgDir, "credentials.toml"),
		MarginaliaPublic: true,  // Owner 2026-12-19: on by default (was D3 opt-in); WEBTILE_SEARCH_MARGINALIA_PUBLIC=0 turns it off.
		EnableGDELT:      false, // M1: off by default unless requested or enabled.
		EnableMwmbl:      true,  // Best-effort secondary Tier B index.
		FeedsPath:        safeDirPath(cfgDir, "feeds.toml"),
		EnableFeeds:      false,
		FeedsPack:        "",
		ContactEmail:     "", // M11: empty by default, never read from git/OS.
		GitHubTokenSrc:   GitHubTokenSourceWebtile,
		SpillDir:         safeDirPath(cacheDir, "spill"),
		SpillMaxBytes:    256 * 1024 * 1024, // M4: 256 MiB cap aligned with webtile-scrape.
		SpillRetention:   24 * time.Hour,    // M4: 24h retention aligned with webtile-scrape.
		LogLevel:         "info",
		LogQueries:       false,
	}
}

func safeDirPath(base, elem string) string {
	if strings.TrimSpace(base) == "" {
		return ""
	}
	return brand.DirPath(base, elem)
}

// Suffixes of the environment variables that carry a credential or a private endpoint, after the WEBTILE_SEARCH_ prefix.
//
//nolint:gosec // G101: environment variable name suffixes, never secret values.
const (
	credentialGitHubToken   = "GITHUB_TOKEN"
	credentialOpenAlexKey   = "OPENALEX_API_KEY"
	credentialMarginaliaKey = "MARGINALIA_API_KEY"
	credentialStackAppsKey  = "STACKAPPS_KEY"
	credentialSearXNGURL    = "SEARXNG_URL"
	credentialSearXNGURLs   = "SEARXNG_URLS"
	credentialKagiKey       = "KAGI_API_KEY"
	credentialExaKey        = "EXA_API_KEY"
	credentialTavilyKey     = "TAVILY_API_KEY"
	credentialBraveKey      = "BRAVE_API_KEY"
	credentialSerperKey     = "SERPER_API_KEY"
	credentialParallelKey   = "PARALLEL_API_KEY"
	credentialMojeekKey     = "MOJEEK_API_KEY"
)

// CredentialEnvVars returns the names, never the values, of the environment variables that override a credential or the
// SearXNG endpoint from credentials.toml. A harness that starts the MCP server with a scrubbed environment has to be told
// to pass these on.
func CredentialEnvVars() []string {
	suffixes := []string{
		credentialGitHubToken, credentialOpenAlexKey, credentialMarginaliaKey, credentialStackAppsKey, credentialSearXNGURL, credentialSearXNGURLs,
		credentialKagiKey, credentialExaKey, credentialTavilyKey, credentialBraveKey, credentialSerperKey,
		credentialParallelKey, credentialMojeekKey,
	}
	names := make([]string, len(suffixes))
	for i, suffix := range suffixes {
		names[i] = brand.EnvVar(suffix)
	}
	return names
}

// absentConfigFile reports whether err from loading a config or credentials file means that the file is not there. A
// default path whose parent directory is a regular file (ENOTDIR, for example an XDG directory that points under a file in a
// sandbox) counts as absent. An explicitly configured path keeps that error, so a mistake in WEBTILE_SEARCH_*_FILE is reported.
func absentConfigFile(err error, explicit bool) bool {
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	return !explicit && errors.Is(err, syscall.ENOTDIR)
}

// LoadFromEnv loads config.toml (if present), credentials.toml (if present and 0600),
// and applies WEBTILE_SEARCH_* overrides onto Default().
func LoadFromEnv() (Config, error) {
	cfg := Default()
	explicitConfig := false
	if p := strings.TrimSpace(os.Getenv(brand.EnvVar("CONFIG_FILE"))); p != "" {
		cfg.ConfigPath = p
		explicitConfig = true
	}
	if cfg.ConfigPath != "" {
		if err := LoadConfigFile(&cfg, cfg.ConfigPath); err != nil {
			if !absentConfigFile(err, explicitConfig) {
				return cfg, err
			}
		}
	}
	cfgSearXURL := cfg.Credentials.SearXNGURL
	cfgSearXURLs := cfg.Credentials.SearXNGURLs
	cfgSearXSrc := cfg.Credentials.SourceOf("searxng")

	explicitCredentials := false
	if p := strings.TrimSpace(os.Getenv(brand.EnvVar("CREDENTIALS_FILE"))); p != "" {
		cfg.CredentialsPath = p
		explicitCredentials = true
	}
	if cfg.CredentialsPath != "" {
		if creds, err := LoadCredentialsFile(cfg.CredentialsPath); err != nil {
			if !absentConfigFile(err, explicitCredentials) {
				return cfg, err
			}
		} else {
			cfg.Credentials = creds
			if cfg.Credentials.SearXNGURL == "" && len(cfg.Credentials.SearXNGURLs) == 0 && (cfgSearXURL != "" || len(cfgSearXURLs) > 0) {
				cfg.Credentials.SearXNGURL = cfgSearXURL
				cfg.Credentials.SearXNGURLs = cfgSearXURLs
				if cfg.Credentials.Sources == nil {
					cfg.Credentials.Sources = make(map[string]string)
				}
				if cfgSearXSrc != "" && cfgSearXSrc != "none" {
					cfg.Credentials.Sources["searxng"] = cfgSearXSrc
				}
			}
		}
	}

	if err := applyEnv(&cfg); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func applyEnv(cfg *Config) error {
	strEnv := func(suffix string) (string, bool) {
		v, ok := os.LookupEnv(brand.EnvVar(suffix))
		return strings.TrimSpace(v), ok
	}
	if v, ok := strEnv("LISTEN"); ok && v != "" {
		cfg.ListenAddr = v
	}
	if v, ok := strEnv("SOCKET"); ok && v != "" {
		cfg.SocketPath = v
	}
	if v, ok := strEnv("AUTH_TOKEN"); ok {
		cfg.AuthToken = v
	}
	if v, ok := strEnv("DAEMON_IDLE"); ok && v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return serr.Wrap(serr.CodeInvalidRequest, "invalid WEBTILE_SEARCH_DAEMON_IDLE", err)
		}
		cfg.DaemonIdle = d
	}
	if v, ok := strEnv("CACHE_MB"); ok && v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return serr.Wrap(serr.CodeInvalidRequest, "invalid WEBTILE_SEARCH_CACHE_MB", err)
		}
		cfg.CacheMB = n
	}
	if v, ok := strEnv("CACHE_TTL"); ok && v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return serr.Wrap(serr.CodeInvalidRequest, "invalid WEBTILE_SEARCH_CACHE_TTL", err)
		}
		cfg.CacheTTLWeb = d
	}
	if v, ok := strEnv("CACHE_TTL_VERTICAL"); ok && v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return serr.Wrap(serr.CodeInvalidRequest, "invalid WEBTILE_SEARCH_CACHE_TTL_VERTICAL", err)
		}
		cfg.CacheTTLVertical = d
	}
	if v, ok := strEnv("MAX_BODY_MB"); ok && v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return serr.Wrap(serr.CodeInvalidRequest, "invalid WEBTILE_SEARCH_MAX_BODY_MB", err)
		}
		cfg.MaxBodyMB = n
	}
	if v, ok := strEnv("ALLOWED_HOSTS"); ok {
		cfg.AllowedHosts = splitCommaList(v)
	}
	if v, ok := strEnv("LOG_QUERIES"); ok && v != "" {
		b, err := parseBool(v)
		if err != nil {
			return serr.Wrap(serr.CodeInvalidRequest, "invalid WEBTILE_SEARCH_LOG_QUERIES", err)
		}
		cfg.LogQueries = b
	}
	if v, ok := strEnv("SPILL_DIR"); ok && v != "" {
		cfg.SpillDir = v
	}
	if v, ok := strEnv("GO_MEM_LIMIT"); ok && v != "" {
		cfg.GoMemLimit = v
	}
	if v, ok := strEnv("MAX_WEB"); ok && v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return serr.Wrap(serr.CodeInvalidRequest, "invalid WEBTILE_SEARCH_MAX_WEB", err)
		}
		cfg.MaxWeb = n
	}
	if v, ok := strEnv("MAX_VERTICAL"); ok && v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return serr.Wrap(serr.CodeInvalidRequest, "invalid WEBTILE_SEARCH_MAX_VERTICAL", err)
		}
		cfg.MaxVertical = n
	}
	if v, ok := strEnv("MAX_PER_ENGINE"); ok && v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return serr.Wrap(serr.CodeInvalidRequest, "invalid WEBTILE_SEARCH_MAX_PER_ENGINE", err)
		}
		cfg.MaxPerEngine = n
	}
	if v, ok := strEnv("TLS_PROFILE"); ok && v != "" {
		cfg.TLSProfile = TLSProfile(strings.ToLower(v))
	}
	if v, ok := strEnv("ALLOW_PRIVATE"); ok && v != "" {
		b, err := parseBool(v)
		if err != nil {
			return serr.Wrap(serr.CodeInvalidRequest, "invalid WEBTILE_SEARCH_ALLOW_PRIVATE", err)
		}
		cfg.AllowPrivate = b
	}
	if v, ok := strEnv("EGRESS"); ok && v != "" {
		cfg.Egress = EgressMode(strings.ToLower(v))
	}
	if v, ok := strEnv("WG_CONFIG"); ok && v != "" {
		cfg.WGConfigPath = v
	}
	if v, ok := strEnv("CONTACT_EMAIL"); ok {
		cfg.ContactEmail = v
	}
	if v, ok := strEnv("GITHUB_TOKEN_SOURCE"); ok && v != "" {
		cfg.GitHubTokenSrc = GitHubTokenSource(strings.ToLower(v))
	}
	if v, ok := strEnv("MARGINALIA_PUBLIC"); ok && v != "" {
		b, err := parseBool(v)
		if err != nil {
			return serr.Wrap(serr.CodeInvalidRequest, "invalid WEBTILE_SEARCH_MARGINALIA_PUBLIC", err)
		}
		cfg.MarginaliaPublic = b
	}
	if v, ok := strEnv("ENABLE_GDELT"); ok && v != "" {
		b, err := parseBool(v)
		if err != nil {
			return serr.Wrap(serr.CodeInvalidRequest, "invalid WEBTILE_SEARCH_ENABLE_GDELT", err)
		}
		cfg.EnableGDELT = b
	}
	if v, ok := strEnv("ENABLE_MWMBL"); ok && v != "" {
		b, err := parseBool(v)
		if err != nil {
			return serr.Wrap(serr.CodeInvalidRequest, "invalid WEBTILE_SEARCH_ENABLE_MWMBL", err)
		}
		cfg.EnableMwmbl = b
	}
	if v, ok := strEnv("FEEDS_PATH"); ok {
		cfg.FeedsPath = v
	}
	if v, ok := strEnv("ENABLE_FEEDS"); ok && v != "" {
		b, err := parseBool(v)
		if err != nil {
			return serr.Wrap(serr.CodeInvalidRequest, "invalid WEBTILE_SEARCH_ENABLE_FEEDS", err)
		}
		cfg.EnableFeeds = b
	}
	if v, ok := strEnv("FEEDS_PACK"); ok {
		cfg.FeedsPack = strings.ToLower(v)
	}
	if v, ok := strEnv("LOG_LEVEL"); ok && v != "" {
		cfg.LogLevel = strings.ToLower(v)
	}
	if v, ok := strEnv("UPDATE_CHECK"); ok && v != "" {
		lv := strings.ToLower(v)
		if lv != "on" && lv != "off" {
			return serr.New(serr.CodeInvalidRequest, "WEBTILE_SEARCH_UPDATE_CHECK must be on or off")
		}
		cfg.UpdateCheckEnv = lv
	}

	// Credential env overrides (take precedence over credentials.toml).
	if cfg.Credentials.Sources == nil {
		cfg.Credentials.Sources = make(map[string]string)
	}
	overrideStr := func(suffix, name string, dst *string) {
		if v, ok := strEnv(suffix); ok && v != "" {
			*dst = v
			cfg.Credentials.Sources[name] = "env"
		}
	}
	overrideStr(credentialGitHubToken, "github", &cfg.Credentials.GitHubToken)
	overrideStr(credentialOpenAlexKey, "openalex", &cfg.Credentials.OpenAlexAPIKey)
	overrideStr(credentialMarginaliaKey, "marginalia", &cfg.Credentials.MarginaliaAPIKey)
	overrideStr(credentialStackAppsKey, "stackexchange", &cfg.Credentials.StackAppsKey)
	searxURL, hasSearxURL := strEnv(credentialSearXNGURL)
	searxURLsRaw, hasSearxURLs := strEnv(credentialSearXNGURLs)
	var searxURLs []string
	if hasSearxURLs {
		searxURLs = splitCommaList(searxURLsRaw)
	}
	if hasSearxURL && searxURL != "" {
		cfg.Credentials.SearXNGURL = searxURL
		if len(searxURLs) == 0 {
			cfg.Credentials.SearXNGURLs = nil
		}
		cfg.Credentials.Sources["searxng"] = "env"
	}
	if len(searxURLs) > 0 {
		cfg.Credentials.SearXNGURLs = searxURLs
		if !hasSearxURL || searxURL == "" {
			cfg.Credentials.SearXNGURL = ""
		}
		cfg.Credentials.Sources["searxng"] = "env"
	}
	if cfg.Credentials.SearXNGURL == "" && len(cfg.Credentials.SearXNGURLs) > 0 {
		cfg.Credentials.SearXNGURL = cfg.Credentials.SearXNGURLs[0]
	}
	overrideStr(credentialKagiKey, "kagi", &cfg.Credentials.KagiAPIKey)
	overrideStr(credentialExaKey, "exa", &cfg.Credentials.ExaAPIKey)
	overrideStr(credentialTavilyKey, "tavily", &cfg.Credentials.TavilyAPIKey)
	overrideStr(credentialBraveKey, "brave_api", &cfg.Credentials.BraveAPIKey)
	overrideStr(credentialSerperKey, "serper", &cfg.Credentials.SerperAPIKey)
	overrideStr(credentialParallelKey, "parallel", &cfg.Credentials.ParallelAPIKey)
	overrideStr(credentialMojeekKey, "mojeek_api", &cfg.Credentials.MojeekAPIKey)

	// Q6: Only read ambient GITHUB_TOKEN when explicitly opted in via GitHubTokenSourceEnv.
	if cfg.Credentials.GitHubToken == "" && cfg.GitHubTokenSrc == GitHubTokenSourceEnv {
		if tok := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); tok != "" {
			cfg.Credentials.GitHubToken = tok
			cfg.Credentials.Sources["github"] = "ambient_env"
		}
	}
	return nil
}

// LoadCredentialsFile reads a flat key = "value" credentials.toml file, refusing symlinks,
// non-regular files, oversized files (>128 KiB), or group/other-readable permissions on Unix (M5).
func LoadCredentialsFile(path string) (Credentials, error) {
	var creds Credentials
	data, err := readRegularFileBounded(path, 128*1024, true, "credentials file")
	if err != nil {
		return creds, err
	}

	creds.Sources = make(map[string]string)
	setCred := func(name string, dst *string, val string) {
		*dst = val
		if val != "" {
			creds.Sources[name] = "credentials.toml"
		}
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	lineNo := 0
	for sc.Scan() {
		lineNo++
		rawLine := sc.Text()
		if lineNo == 1 {
			rawLine = strings.TrimPrefix(rawLine, "\uFEFF")
		}
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "[") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return creds, serr.New(serr.CodeInvalidRequest, fmt.Sprintf("credentials file line %d: expected key = value", lineNo))
		}
		key := strings.ToLower(strings.TrimSpace(k))
		if key == "searxng_urls" {
			urls, err := parseTOMLStringList(v)
			if err != nil {
				return creds, serr.New(serr.CodeInvalidRequest, fmt.Sprintf("credentials file line %d: %v", lineNo, err))
			}
			creds.SearXNGURLs = urls
			if len(urls) > 0 {
				creds.Sources["searxng"] = "credentials.toml"
			}
			continue
		}
		val, err := parseTOMLValue(v)
		if err != nil {
			return creds, serr.New(serr.CodeInvalidRequest, fmt.Sprintf("credentials file line %d: %v", lineNo, err))
		}
		switch key {
		case "github_token":
			setCred("github", &creds.GitHubToken, val)
		case "openalex_api_key":
			setCred("openalex", &creds.OpenAlexAPIKey, val)
		case "marginalia_api_key":
			setCred("marginalia", &creds.MarginaliaAPIKey, val)
		case "stackapps_key":
			setCred("stackexchange", &creds.StackAppsKey, val)
		case "searxng_url":
			setCred("searxng", &creds.SearXNGURL, val)
		case "kagi_api_key":
			setCred("kagi", &creds.KagiAPIKey, val)
		case "exa_api_key":
			setCred("exa", &creds.ExaAPIKey, val)
		case "tavily_api_key":
			setCred("tavily", &creds.TavilyAPIKey, val)
		case "brave_api_key":
			setCred("brave_api", &creds.BraveAPIKey, val)
		case "serper_api_key":
			setCred("serper", &creds.SerperAPIKey, val)
		case "parallel_api_key":
			setCred("parallel", &creds.ParallelAPIKey, val)
		case "mojeek_api_key":
			setCred("mojeek_api", &creds.MojeekAPIKey, val)
		default:
			return creds, serr.New(serr.CodeInvalidRequest, fmt.Sprintf("credentials file line %d: unknown key %q", lineNo, key))
		}
	}
	if err := sc.Err(); err != nil {
		return creds, err
	}
	return creds, nil
}

// LoadConfigFile reads a flat key = value config.toml file into cfg, refusing symlinks,
// non-regular files, and oversized (>128 KiB) files.
func LoadConfigFile(cfg *Config, path string) error {
	if cfg == nil {
		return serr.New(serr.CodeInvalidRequest, "config destination is nil")
	}
	data, err := readRegularFileBounded(path, 128*1024, false, "config file")
	if err != nil {
		return err
	}

	sc := bufio.NewScanner(bytes.NewReader(data))
	lineNo := 0
	for sc.Scan() {
		lineNo++
		rawLine := sc.Text()
		if lineNo == 1 {
			rawLine = strings.TrimPrefix(rawLine, "\uFEFF")
		}
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "[") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return serr.New(serr.CodeInvalidRequest, fmt.Sprintf("config file line %d: expected key = value", lineNo))
		}
		key := strings.ToLower(strings.TrimSpace(k))
		if key == "allowed_hosts" {
			hosts, err := parseTOMLStringList(v)
			if err != nil {
				return serr.New(serr.CodeInvalidRequest, fmt.Sprintf("config file line %d: %v", lineNo, err))
			}
			cfg.AllowedHosts = hosts
			continue
		}
		if key == "searxng_urls" {
			urls, err := parseTOMLStringList(v)
			if err != nil {
				return serr.New(serr.CodeInvalidRequest, fmt.Sprintf("config file line %d: %v", lineNo, err))
			}
			cfg.Credentials.SearXNGURLs = urls
			if len(urls) > 0 {
				if cfg.Credentials.Sources == nil {
					cfg.Credentials.Sources = make(map[string]string)
				}
				cfg.Credentials.Sources["searxng"] = "config.toml"
			}
			continue
		}
		val, err := parseTOMLValue(v)
		if err != nil {
			return serr.New(serr.CodeInvalidRequest, fmt.Sprintf("config file line %d: %v", lineNo, err))
		}
		switch key {
		case "listen":
			cfg.ListenAddr = val
		case "socket":
			cfg.SocketPath = val
		case "egress":
			cfg.Egress = EgressMode(strings.ToLower(val))
		case "wg_config":
			cfg.WGConfigPath = val
		case "tls_profile":
			cfg.TLSProfile = TLSProfile(strings.ToLower(val))
		case "allow_private":
			b, err := parseBool(val)
			if err != nil {
				return serr.New(serr.CodeInvalidRequest, fmt.Sprintf("config file line %d: %v", lineNo, err))
			}
			cfg.AllowPrivate = b
		case "cache_mb":
			n, err := strconv.Atoi(val)
			if err != nil {
				return serr.New(serr.CodeInvalidRequest, fmt.Sprintf("config file line %d: invalid cache_mb", lineNo))
			}
			cfg.CacheMB = n
		case "cache_ttl_web":
			d, err := time.ParseDuration(val)
			if err != nil {
				return serr.New(serr.CodeInvalidRequest, fmt.Sprintf("config file line %d: invalid cache_ttl_web", lineNo))
			}
			cfg.CacheTTLWeb = d
		case "cache_ttl_vertical":
			d, err := time.ParseDuration(val)
			if err != nil {
				return serr.New(serr.CodeInvalidRequest, fmt.Sprintf("config file line %d: invalid cache_ttl_vertical", lineNo))
			}
			cfg.CacheTTLVertical = d
		case "max_body_mb":
			n, err := strconv.Atoi(val)
			if err != nil {
				return serr.New(serr.CodeInvalidRequest, fmt.Sprintf("config file line %d: invalid max_body_mb", lineNo))
			}
			cfg.MaxBodyMB = n
		case "daemon_idle":
			d, err := time.ParseDuration(val)
			if err != nil {
				return serr.New(serr.CodeInvalidRequest, fmt.Sprintf("config file line %d: invalid daemon_idle", lineNo))
			}
			cfg.DaemonIdle = d
		case "contact_email":
			cfg.ContactEmail = val
		case "log_queries":
			b, err := parseBool(val)
			if err != nil {
				return serr.New(serr.CodeInvalidRequest, fmt.Sprintf("config file line %d: %v", lineNo, err))
			}
			cfg.LogQueries = b
		case "spill_dir":
			cfg.SpillDir = val
		case "enable_gdelt":
			b, err := parseBool(val)
			if err != nil {
				return serr.New(serr.CodeInvalidRequest, fmt.Sprintf("config file line %d: %v", lineNo, err))
			}
			cfg.EnableGDELT = b
		case "feeds_path":
			cfg.FeedsPath = val
		case "enable_feeds":
			b, err := parseBool(val)
			if err != nil {
				return serr.New(serr.CodeInvalidRequest, fmt.Sprintf("config file line %d: %v", lineNo, err))
			}
			cfg.EnableFeeds = b
		case "feeds_pack":
			cfg.FeedsPack = strings.ToLower(strings.TrimSpace(val))
		case "marginalia_public":
			b, err := parseBool(val)
			if err != nil {
				return serr.New(serr.CodeInvalidRequest, fmt.Sprintf("config file line %d: %v", lineNo, err))
			}
			cfg.MarginaliaPublic = b
		case "github_token_source":
			cfg.GitHubTokenSrc = GitHubTokenSource(strings.ToLower(val))
		case "searxng_url":
			cfg.Credentials.SearXNGURL = val
			if val != "" {
				if cfg.Credentials.Sources == nil {
					cfg.Credentials.Sources = make(map[string]string)
				}
				cfg.Credentials.Sources["searxng"] = "config.toml"
			}
		case "update_check":
			lv := strings.ToLower(strings.TrimSpace(val))
			switch lv {
			case "on", "true", "1", "yes":
				cfg.UpdateCheckEnv = "on"
			case "off", "false", "0", "no":
				cfg.UpdateCheckEnv = "off"
			default:
				return serr.New(serr.CodeInvalidRequest, fmt.Sprintf("config file line %d: update_check must be on or off", lineNo))
			}
		default:
			return serr.New(serr.CodeInvalidRequest, fmt.Sprintf("config file line %d: unknown key %q", lineNo, key))
		}
	}
	return sc.Err()
}

// SaveConfigKey atomically sets or updates key = value in a 0600 config.toml inside a 0700 directory,
// refusing symlinked targets or symlinked parent directories.
func SaveConfigKey(path, key, value string) error {
	path = strings.TrimSpace(path)
	key = strings.ToLower(strings.TrimSpace(key))
	if path == "" {
		return serr.New(serr.CodeInvalidRequest, "config path is empty")
	}
	if key == "" || strings.ContainsAny(key, " \t\r\n=#[]\"'") {
		return serr.New(serr.CodeInvalidRequest, "invalid config key")
	}
	if strings.ContainsAny(value, "\r\n\x00") {
		return serr.New(serr.CodeInvalidRequest, "config value contains invalid control character")
	}

	dir := filepath.Dir(path)
	if err := ensureSafeConfigDir(dir); err != nil {
		return err
	}

	var lines []string
	if info, err := os.Lstat(path); err == nil { //nolint:gosec // Caller-configured path validated below as regular file.
		if !info.Mode().IsRegular() {
			return serr.New(serr.CodeInvalidRequest, "config file must be a regular file (not a symlink or directory)")
		}
		raw, err := readRegularFileBounded(path, 128*1024, false, "config file")
		if err != nil {
			return err
		}
		rawStr := strings.ReplaceAll(string(raw), "\r\n", "\n")
		rawStr = strings.TrimSuffix(rawStr, "\n")
		if rawStr != "" {
			lines = strings.Split(rawStr, "\n")
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	formatted := key + " = " + formatTOMLValue(key, value)
	filtered := make([]string, 0, len(lines)+1)
	replaced := false
	for _, rawLine := range lines {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") && !strings.HasPrefix(trimmed, "[") {
			if k, _, ok := strings.Cut(trimmed, "="); ok && strings.EqualFold(strings.TrimSpace(k), key) {
				if !replaced {
					filtered = append(filtered, formatted)
					replaced = true
				}
				continue
			}
		}
		filtered = append(filtered, rawLine)
	}
	if !replaced {
		filtered = append(filtered, formatted)
	}
	out := strings.Join(filtered, "\n") + "\n"

	tmp, err := os.CreateTemp(dir, ".config-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.WriteString(out); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil { //nolint:gosec // Temp file created inside verified directory.
		return err
	}
	cleanup = false
	return nil
}

func ensureSafeConfigDir(dir string) error {
	cleanDir := filepath.Clean(dir)
	cleanTmp := filepath.Clean(os.TempDir())
	for cur := cleanDir; cur != ""; {
		if cleanTmp != "" && cur == cleanTmp {
			break
		}
		if runtime.GOOS == "darwin" && (cur == "/var" || cur == "/tmp" || cur == "/etc") {
			break
		}
		info, err := os.Lstat(cur) //nolint:gosec // Validating directory ancestors against symlinks.
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return serr.New(serr.CodeInvalidRequest, "refusing symlinked config directory: "+cur)
			}
			if !info.IsDir() {
				return serr.New(serr.CodeInvalidRequest, "config parent is not a directory: "+cur)
			}
		} else if !os.IsNotExist(err) {
			return err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	if err := os.MkdirAll(cleanDir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(cleanDir) //nolint:gosec // Verified directory creation.
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return serr.New(serr.CodeInvalidRequest, "config directory must be a real directory")
	}
	return nil
}

func formatTOMLValue(key, value string) string {
	switch key {
	case "allow_private", "log_queries", "enable_gdelt", "enable_feeds", "marginalia_public":
		if b, err := parseBool(value); err == nil {
			return strconv.FormatBool(b)
		}
	case "cache_mb", "max_body_mb":
		if n, err := strconv.Atoi(strings.TrimSpace(value)); err == nil {
			return strconv.Itoa(n)
		}
	}
	return strconv.Quote(value)
}

func parseTOMLValue(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if s[0] == '"' {
		escaped := false
		for i := 1; i < len(s); i++ {
			if escaped {
				escaped = false
				continue
			}
			if s[i] == '\\' {
				escaped = true
				continue
			}
			if s[i] == '"' {
				rest := strings.TrimSpace(s[i+1:])
				if rest != "" && !strings.HasPrefix(rest, "#") {
					return "", fmt.Errorf("unexpected trailing characters after string")
				}
				val, err := strconv.Unquote(s[:i+1])
				if err != nil {
					return "", fmt.Errorf("invalid double-quoted string: %w", err)
				}
				return val, nil
			}
		}
		return "", fmt.Errorf("unterminated double-quoted string")
	}
	if s[0] == '\'' {
		end := strings.IndexByte(s[1:], '\'')
		if end < 0 {
			return "", fmt.Errorf("unterminated single-quoted string")
		}
		closeIdx := 1 + end
		rest := strings.TrimSpace(s[closeIdx+1:])
		if rest != "" && !strings.HasPrefix(rest, "#") {
			return "", fmt.Errorf("unexpected trailing characters after literal string")
		}
		return s[1:closeIdx], nil
	}
	if hash := strings.IndexByte(s, '#'); hash >= 0 {
		s = s[:hash]
	}
	return strings.TrimSpace(s), nil
}

func parseTOMLStringList(raw string) ([]string, error) {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "[") {
		val, err := parseTOMLValue(s)
		if err != nil {
			return nil, err
		}
		return splitCommaList(val), nil
	}
	inDouble := false
	inSingle := false
	escaped := false
	closeIdx := -1
	for i := 1; i < len(s); i++ {
		ch := s[i]
		if inDouble {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if ch == '\'' {
				inSingle = false
			}
			continue
		}
		switch ch {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case ']':
			closeIdx = i
		}
		if closeIdx >= 0 {
			break
		}
	}
	if closeIdx < 0 {
		return nil, fmt.Errorf("unterminated array")
	}
	rest := strings.TrimSpace(s[closeIdx+1:])
	if rest != "" && !strings.HasPrefix(rest, "#") {
		return nil, fmt.Errorf("unexpected trailing characters after array")
	}
	inner := strings.TrimSpace(s[1:closeIdx])
	if inner == "" {
		return nil, nil
	}
	var out []string
	var cur strings.Builder
	inDouble = false
	inSingle = false
	escaped = false
	flush := func() error {
		tok := strings.TrimSpace(cur.String())
		cur.Reset()
		if tok == "" {
			return nil
		}
		val, err := parseTOMLValue(tok)
		if err != nil {
			return err
		}
		if val != "" {
			out = append(out, val)
		}
		return nil
	}
	for i := 0; i < len(inner); i++ {
		ch := inner[i]
		if inDouble {
			cur.WriteByte(ch)
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			cur.WriteByte(ch)
			if ch == '\'' {
				inSingle = false
			}
			continue
		}
		switch ch {
		case '"':
			inDouble = true
			cur.WriteByte(ch)
		case '\'':
			inSingle = true
			cur.WriteByte(ch)
		case ',':
			if err := flush(); err != nil {
				return nil, err
			}
		default:
			cur.WriteByte(ch)
		}
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return out, nil
}

func splitCommaList(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// ValidateBase checks non-listener bounds and security invariants.
func (c Config) ValidateBase() error {
	if c.CacheMB < 0 || c.CacheMB > 256 {
		return serr.New(serr.CodeInvalidRequest, "cache-mb must be between 0 and 256")
	}
	if c.CacheTTLWeb < 0 || c.CacheTTLVertical < 0 || c.DaemonIdle < 0 {
		return serr.New(serr.CodeInvalidRequest, "durations must be non-negative")
	}
	if c.SpillMaxBytes < 0 || c.SpillRetention < 0 {
		return serr.New(serr.CodeInvalidRequest, "spill retention and byte limit must be non-negative")
	}
	if c.MaxWeb < 1 || c.MaxWeb > 128 {
		return serr.New(serr.CodeInvalidRequest, "max-web must be between 1 and 128")
	}
	if c.MaxVertical < 1 || c.MaxVertical > 128 {
		return serr.New(serr.CodeInvalidRequest, "max-vertical must be between 1 and 128")
	}
	if c.MaxPerEngine < 1 || c.MaxPerEngine > 16 {
		return serr.New(serr.CodeInvalidRequest, "max-per-engine must be between 1 and 16")
	}
	if c.MaxBodyMB < 1 || c.MaxBodyMB > 64 {
		return serr.New(serr.CodeInvalidRequest, "max-body-mb must be between 1 and 64")
	}
	if c.DNSCacheEntries < 0 || c.DNSCacheEntries > 65536 {
		return serr.New(serr.CodeInvalidRequest, "dns-cache must be between 0 and 65536")
	}
	for _, r := range c.ContactEmail {
		if r < 0x20 || r == 0x7f {
			return serr.New(serr.CodeInvalidRequest, "contact-email must not contain control characters")
		}
	}
	switch c.TLSProfile {
	case TLSProfileChrome, TLSProfileFirefox, TLSProfileStd:
	default:
		return serr.New(serr.CodeInvalidRequest, "tls-profile must be chrome, firefox, or std")
	}
	switch c.Egress {
	case EgressDirect, EgressWireGuard:
	default:
		return serr.New(serr.CodeInvalidRequest, "egress must be direct or wireguard")
	}
	switch c.GitHubTokenSrc {
	case GitHubTokenSourceWebtile, GitHubTokenSourceEnv:
	default:
		return serr.New(serr.CodeInvalidRequest, "github-token-source must be webtile or env")
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		return serr.New(serr.CodeInvalidRequest, "log-level must be debug, info, warn, or error")
	}
	if !isValidFeedsPack(c.FeedsPack) {
		return serr.New(serr.CodeInvalidRequest, "feeds-pack must be empty, none, off, tech, world, or all")
	}
	return nil
}

func isValidFeedsPack(spec string) bool {
	s := strings.ToLower(strings.TrimSpace(spec))
	if s == "" || s == "none" || s == "off" {
		return true
	}
	for _, part := range splitCommaList(s) {
		switch part {
		case "tech", "world", "all", "none", "off":
		default:
			return false
		}
	}
	return true
}

// ValidateListener checks TCP listener format and authentication invariants (M5).
func (c Config) ValidateListener() error {
	if c.ListenAddr == "" || strings.EqualFold(c.ListenAddr, "off") {
		return nil
	}
	_, portStr, err := net.SplitHostPort(c.ListenAddr)
	if err != nil {
		return serr.New(serr.CodeInvalidRequest, "listen must be host:port or off")
	}
	if _, err := strconv.ParseUint(portStr, 10, 16); err != nil {
		return serr.New(serr.CodeInvalidRequest, "listen port must be 0 to 65535")
	}
	if !IsLoopbackListen(c.ListenAddr) && c.AuthToken == "" {
		return serr.New(serr.CodeInvalidRequest, "non-loopback --listen requires --auth-token or WEBTILE_SEARCH_AUTH_TOKEN")
	}
	// M5: If paid BYOK keys are configured on a TCP listener (even loopback), require auth token.
	if c.Credentials.HasPaidBYOK() && c.AuthToken == "" {
		return serr.New(serr.CodeInvalidRequest, "TCP listener with paid BYOK keys configured requires --auth-token or WEBTILE_SEARCH_AUTH_TOKEN (or use --listen off with Unix socket)")
	}
	return nil
}

// Validate checks bounds and security invariants (including M5 BYOK TCP auth and non-loopback auth).
func (c Config) Validate() error {
	if err := c.ValidateBase(); err != nil {
		return err
	}
	return c.ValidateListener()
}

// IsLoopbackListen reports whether addr binds strictly to a loopback host.
func IsLoopbackListen(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// ConfiguredCredentialNames returns a sorted list of non-empty credential identifiers (never values).
func (c Credentials) ConfiguredCredentialNames() []string {
	var out []string
	add := func(name, val string) {
		if val != "" {
			out = append(out, name)
		}
	}
	add("github", c.GitHubToken)
	add("openalex", c.OpenAlexAPIKey)
	add("marginalia", c.MarginaliaAPIKey)
	add("stackexchange", c.StackAppsKey)
	if len(c.EffectiveSearXNGURLs()) > 0 {
		out = append(out, "searxng")
	}
	add("kagi", c.KagiAPIKey)
	add("exa", c.ExaAPIKey)
	add("tavily", c.TavilyAPIKey)
	add("brave_api", c.BraveAPIKey)
	add("serper", c.SerperAPIKey)
	add("parallel", c.ParallelAPIKey)
	add("mojeek_api", c.MojeekAPIKey)
	sort.Strings(out)
	return out
}

// SecurityFingerprint computes a non-reversible digest of security-relevant daemon settings so
// attaching clients can refuse mismatched daemons (M5) without exposing or hashing secret values (SPEC §3.2).
func (c Config) SecurityFingerprint() string {
	credNames := c.Credentials.ConfiguredCredentialNames()
	credSpecs := make([]string, 0, len(credNames))
	for _, name := range credNames {
		credSpecs = append(credSpecs, name+":"+c.Credentials.SourceOf(name))
	}

	hosts := make([]string, 0, len(c.AllowedHosts))
	for _, h := range c.AllowedHosts {
		if trimmed := strings.ToLower(strings.TrimSpace(h)); trimmed != "" {
			hosts = append(hosts, trimmed)
		}
	}
	sort.Strings(hosts)

	var searxHosts []string
	seenSearx := make(map[string]bool)
	for _, raw := range c.Credentials.EffectiveSearXNGURLs() {
		if u, err := url.Parse(raw); err == nil && u.Host != "" {
			h := strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
			if !seenSearx[h] {
				seenSearx[h] = true
				searxHosts = append(searxHosts, h)
			}
		}
	}
	sort.Strings(searxHosts)
	searxHost := strings.Join(searxHosts, ",")

	mac := hmac.New(sha256.New, []byte("webtile-search-daemon-fp-v2"))
	_, _ = fmt.Fprintf(
		mac,
		"egress=%s|wg=%s|allow_private=%t|tls=%s|auth=%t|hosts=%s|marginalia_pub=%t|gdelt=%t|ghsrc=%s|contact=%t|searxng=%s|creds=%s",
		c.Egress,
		c.WGConfigPath,
		c.AllowPrivate,
		c.TLSProfile,
		c.AuthToken != "",
		strings.Join(hosts, ","),
		c.MarginaliaPublic,
		c.EnableGDELT,
		c.GitHubTokenSrc,
		c.ContactEmail != "",
		searxHost,
		strings.Join(credSpecs, ","),
	)
	_, _ = fmt.Fprintf(
		mac,
		"|feeds=%t|feeds_pack=%s|feeds_path=%s",
		c.EnableFeeds,
		strings.ToLower(strings.TrimSpace(c.FeedsPack)),
		strings.TrimSpace(c.FeedsPath),
	)
	return hex.EncodeToString(mac.Sum(nil))[:24]
}

func parseBool(v string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	default:
		return false, fmt.Errorf("invalid boolean %q", v)
	}
}
