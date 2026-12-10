// Package config handles layered configuration, 0600 credentials loading, bounds validation,
// and daemon security-setting fingerprinting for webtile-search.
package config

import (
	"bufio"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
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

// Config holds the full validated runtime configuration for webtile-search.
type Config struct {
	ListenAddr       string
	SocketPath       string
	AuthToken        string
	AllowedHosts     []string
	DaemonIdle       time.Duration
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
	CredentialsPath  string
	Credentials      Credentials
	MarginaliaPublic bool
	EnableGDELT      bool
	EnableMwmbl      bool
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
	runtimeDir := defaultRuntimeDir(cacheDir)
	return Config{
		ListenAddr:       brand.DefaultListenAddr,
		SocketPath:       filepath.Join(runtimeDir, "daemon.sock"),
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
		CredentialsPath:  safeDirPath(cfgDir, "credentials.toml"),
		MarginaliaPublic: false, // Settled owner decision D3 (opt-in only).
		EnableGDELT:      false, // M1: off by default unless requested or enabled.
		EnableMwmbl:      true,  // Best-effort secondary Tier B index.
		ContactEmail:     "",    // M11: empty by default, never read from git/OS.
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

func defaultRuntimeDir(cacheDir string) string {
	if runtime.GOOS != "windows" {
		if xdg := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); xdg != "" {
			return brand.DirPath(xdg)
		}
	}
	if strings.TrimSpace(cacheDir) != "" {
		return brand.DirPath(cacheDir, "run")
	}
	return ""
}

// LoadFromEnv loads credentials.toml (if present and 0600) and applies WEBTILE_SEARCH_* overrides onto Default().
func LoadFromEnv() (Config, error) {
	cfg := Default()
	if p := strings.TrimSpace(os.Getenv(brand.EnvVar("CREDENTIALS_FILE"))); p != "" {
		cfg.CredentialsPath = p
	}
	if cfg.CredentialsPath != "" {
		if creds, err := LoadCredentialsFile(cfg.CredentialsPath); err != nil {
			if !os.IsNotExist(err) {
				return cfg, err
			}
		} else {
			cfg.Credentials = creds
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
	overrideStr("GITHUB_TOKEN", "github", &cfg.Credentials.GitHubToken)
	overrideStr("OPENALEX_API_KEY", "openalex", &cfg.Credentials.OpenAlexAPIKey)
	overrideStr("MARGINALIA_API_KEY", "marginalia", &cfg.Credentials.MarginaliaAPIKey)
	overrideStr("STACKAPPS_KEY", "stackexchange", &cfg.Credentials.StackAppsKey)
	overrideStr("SEARXNG_URL", "searxng", &cfg.Credentials.SearXNGURL)
	overrideStr("KAGI_API_KEY", "kagi", &cfg.Credentials.KagiAPIKey)
	overrideStr("EXA_API_KEY", "exa", &cfg.Credentials.ExaAPIKey)
	overrideStr("TAVILY_API_KEY", "tavily", &cfg.Credentials.TavilyAPIKey)
	overrideStr("BRAVE_API_KEY", "brave_api", &cfg.Credentials.BraveAPIKey)
	overrideStr("SERPER_API_KEY", "serper", &cfg.Credentials.SerperAPIKey)
	overrideStr("PARALLEL_API_KEY", "parallel", &cfg.Credentials.ParallelAPIKey)
	overrideStr("MOJEEK_API_KEY", "mojeek_api", &cfg.Credentials.MojeekAPIKey)

	// Q6: Only read ambient GITHUB_TOKEN when explicitly opted in via GitHubTokenSourceEnv.
	if cfg.Credentials.GitHubToken == "" && cfg.GitHubTokenSrc == GitHubTokenSourceEnv {
		if tok := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); tok != "" {
			cfg.Credentials.GitHubToken = tok
			cfg.Credentials.Sources["github"] = "ambient_env"
		}
	}
	return nil
}

// LoadCredentialsFile reads a flat key = "value" credentials.toml file, refusing non-regular files,
// oversized files (>128 KiB), or group/other-readable permissions on Unix (M5).
func LoadCredentialsFile(path string) (Credentials, error) {
	var creds Credentials
	info, err := os.Lstat(path) //nolint:gosec // Caller-configured credentials path; validated below as regular 0600 file.
	if err != nil {
		return creds, err
	}
	if !info.Mode().IsRegular() {
		return creds, serr.New(serr.CodeInvalidRequest, "credentials file must be a regular file (not a symlink or directory)")
	}
	if info.Size() > 128*1024 {
		return creds, serr.New(serr.CodeBodyTooLarge, "credentials file exceeds 128 KiB")
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return creds, serr.New(serr.CodeInvalidRequest, fmt.Sprintf("credentials file %s has mode %04o; must be 0600", path, info.Mode().Perm()))
	}

	f, err := os.Open(path) //nolint:gosec // Path is validated above and caller-configured.
	if err != nil {
		return creds, err
	}
	defer func() { _ = f.Close() }()

	creds.Sources = make(map[string]string)
	setCred := func(name string, dst *string, val string) {
		*dst = val
		if val != "" {
			creds.Sources[name] = "credentials.toml"
		}
	}
	sc := bufio.NewScanner(f)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "[") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return creds, serr.New(serr.CodeInvalidRequest, fmt.Sprintf("credentials file line %d: expected key = value", lineNo))
		}
		key := strings.ToLower(strings.TrimSpace(k))
		val := strings.TrimSpace(v)
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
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

// Validate checks bounds and security invariants (including M5 BYOK TCP auth and non-loopback auth).
func (c Config) Validate() error {
	if c.CacheMB < 0 || c.CacheMB > 256 {
		return serr.New(serr.CodeInvalidRequest, "cache-mb must be between 0 and 256")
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
	if c.ListenAddr != "" && !strings.EqualFold(c.ListenAddr, "off") {
		if !IsLoopbackListen(c.ListenAddr) && c.AuthToken == "" {
			return serr.New(serr.CodeInvalidRequest, "non-loopback --listen requires --auth-token or WEBTILE_SEARCH_AUTH_TOKEN")
		}
		// M5: If paid BYOK keys are configured on a TCP listener (even loopback), require auth token.
		if c.Credentials.HasPaidBYOK() && c.AuthToken == "" {
			return serr.New(serr.CodeInvalidRequest, "TCP listener with paid BYOK keys configured requires --auth-token or WEBTILE_SEARCH_AUTH_TOKEN (or use --listen off with Unix socket)")
		}
	}
	return nil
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
	add("stackapps", c.StackAppsKey)
	add("searxng", c.SearXNGURL)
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
// attaching clients can refuse mismatched daemons (M5) without exposing secret values.
func (c Config) SecurityFingerprint() string {
	mac := hmac.New(sha256.New, []byte("webtile-search-daemon-fp-v1"))
	_, _ = fmt.Fprintf(mac, "egress=%s|allow_private=%t|marginalia_pub=%t|tls=%s|ghsrc=%s|contact=%t|creds=%s",
		c.Egress, c.AllowPrivate, c.MarginaliaPublic, c.TLSProfile, c.GitHubTokenSrc, c.ContactEmail != "",
		strings.Join(c.Credentials.ConfiguredCredentialNames(), ","))
	// Also bind a hash of key material without exposing any secret.
	for _, s := range []string{
		c.Credentials.GitHubToken, c.Credentials.OpenAlexAPIKey, c.Credentials.MarginaliaAPIKey,
		c.Credentials.StackAppsKey, c.Credentials.SearXNGURL, c.Credentials.KagiAPIKey,
		c.Credentials.ExaAPIKey, c.Credentials.TavilyAPIKey, c.Credentials.BraveAPIKey,
		c.Credentials.SerperAPIKey, c.Credentials.ParallelAPIKey, c.Credentials.MojeekAPIKey,
		c.ContactEmail,
	} {
		sum := sha256.Sum256([]byte(s))
		_, _ = mac.Write(sum[:4])
	}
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
