package config

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestDefaultAndValidate(t *testing.T) {
	t.Parallel()
	cfg := Default()
	if cfg.TLSProfile != TLSProfileChrome {
		t.Fatalf("expected D2 default TLSProfileChrome, got %q", cfg.TLSProfile)
	}
	if !cfg.MarginaliaPublic {
		t.Fatalf("expected MarginaliaPublic true by default (owner 2026-12-19)")
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("default config should validate: %v", err)
	}

	// Non-loopback without auth token must fail.
	bad := cfg
	bad.ListenAddr = "0.0.0.0:4244"
	if err := bad.Validate(); err == nil {
		t.Fatalf("expected non-loopback without auth token to fail")
	}

	// Loopback TCP with paid BYOK key and no auth token must fail (M5).
	byokNoAuth := cfg
	byokNoAuth.Credentials.ExaAPIKey = "test-secret"
	if err := byokNoAuth.Validate(); err == nil {
		t.Fatalf("expected loopback TCP with BYOK key and no auth token to fail")
	}

	// Unix socket only (--listen off) with BYOK key is valid without TCP auth token.
	byokSock := byokNoAuth
	byokSock.ListenAddr = "off"
	if err := byokSock.Validate(); err != nil {
		t.Fatalf("socket-only with BYOK key should validate: %v", err)
	}

	// ValidateBase succeeds for BYOK without auth token, while ValidateListener fails.
	if err := byokNoAuth.ValidateBase(); err != nil {
		t.Fatalf("ValidateBase should ignore TCP listener auth: %v", err)
	}
	if err := byokNoAuth.ValidateListener(); err == nil {
		t.Fatalf("ValidateListener must reject BYOK TCP without auth token")
	}

	// Bad listen format must fail ValidateListener.
	badListen := cfg
	badListen.ListenAddr = "not-host-port"
	badListen.AuthToken = "tok"
	if err := badListen.ValidateListener(); err == nil {
		t.Fatalf("expected invalid ListenAddr format to fail")
	}

	// ContactEmail CR/LF injection must fail ValidateBase.
	badEmail := cfg
	badEmail.ContactEmail = "ops@example.com\r\nX-Evil: 1"
	if err := badEmail.ValidateBase(); err == nil {
		t.Fatalf("expected CR/LF in ContactEmail to fail ValidateBase")
	}
}

func TestLoadCredentialsFilePermissionsAndParsing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := filepath.Join(dir, "credentials.toml")
	content := "# comment\n" +
		"github_token = \"ghp_test#frag\" # inline comment\n" +
		"searxng_url = 'http://127.0.0.1:8080' # literal inline comment\n" +
		"exa_api_key = \"exa_key\"#tight comment\n"
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	creds, err := LoadCredentialsFile(p)
	if err != nil {
		t.Fatalf("LoadCredentialsFile 0600 failed: %v", err)
	}
	if creds.GitHubToken != "ghp_test#frag" || creds.SearXNGURL != "http://127.0.0.1:8080" || creds.ExaAPIKey != "exa_key" {
		t.Fatalf("unexpected creds: %+v", creds)
	}

	if runtime.GOOS != "windows" {
		loose := filepath.Join(dir, "loose.toml")
		if err := os.WriteFile(loose, []byte(content), 0o644); err != nil { //nolint:gosec // Intentionally testing 0644 permission rejection.
			t.Fatal(err)
		}
		if err := os.Chmod(loose, 0o644); err != nil { //nolint:gosec // Override host umask (e.g. 0077) to verify 0644 rejection.
			t.Fatal(err)
		}
		if _, err := LoadCredentialsFile(loose); err == nil {
			t.Fatalf("expected 0644 credentials file to be rejected")
		}

		sym := filepath.Join(dir, "sym.toml")
		if err := os.Symlink(p, sym); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadCredentialsFile(sym); err == nil {
			t.Fatalf("expected symlinked credentials file to be rejected")
		}
	}

	big := filepath.Join(dir, "big.toml")
	if err := os.WriteFile(big, []byte(strings.Repeat("# a\n", 40000)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadCredentialsFile(big); err == nil {
		t.Fatalf("expected oversized credentials file to be rejected")
	}
}

func TestSecurityFingerprintChangesOnKeyOrEgress(t *testing.T) {
	t.Parallel()
	a := Default()
	b := Default()
	if a.SecurityFingerprint() != b.SecurityFingerprint() {
		t.Fatalf("identical configs should share fingerprint")
	}
	b.Egress = EgressWireGuard
	if a.SecurityFingerprint() == b.SecurityFingerprint() {
		t.Fatalf("egress change must alter fingerprint")
	}

	c := Default()
	c.Credentials.ExaAPIKey = "secret-1"
	c.Credentials.Sources = map[string]string{"exa": "env"}
	if a.SecurityFingerprint() == c.SecurityFingerprint() {
		t.Fatalf("credential addition must alter fingerprint")
	}

	// Secret value change with identical key name and source must NOT alter fingerprint (SPEC §3.2).
	cSame := Default()
	cSame.Credentials.ExaAPIKey = "different-secret-value-2"
	cSame.Credentials.Sources = map[string]string{"exa": "env"}
	if c.SecurityFingerprint() != cSame.SecurityFingerprint() {
		t.Fatalf("changing secret value alone must not affect fingerprint")
	}

	// Changing credential provenance/source must alter fingerprint.
	cSrc := Default()
	cSrc.Credentials.ExaAPIKey = "secret-1"
	cSrc.Credentials.Sources = map[string]string{"exa": "credentials.toml"}
	if c.SecurityFingerprint() == cSrc.SecurityFingerprint() {
		t.Fatalf("changing credential source must alter fingerprint")
	}

	// Changing WGConfigPath must alter fingerprint.
	d := Default()
	d.WGConfigPath = "/etc/wireguard/other.conf"
	if a.SecurityFingerprint() == d.SecurityFingerprint() {
		t.Fatalf("changing WGConfigPath must alter fingerprint")
	}
}

func TestConfigTOMLLayeringSaveAndEnvOverrides(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "webtile", "search", "config.toml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	tomlBody := `# Webtile Search config
egress = "wireguard" # inline comment
tls_profile = "firefox"
allow_private = true
cache_mb = 32
cache_ttl_web = "10m"
cache_ttl_vertical = "45m"
max_body_mb = 8
daemon_idle = "15m"
contact_email = "team@example.com"
allowed_hosts = ["alpha.local", "beta.local"]
log_queries = true
spill_dir = "/tmp/spill-custom"
enable_gdelt = true
marginalia_public = true
github_token_source = "env"
update_check = "on"
`
	if err := os.WriteFile(cfgPath, []byte(tomlBody), 0o600); err != nil {
		t.Fatal(err)
	}

	// Test SaveConfigKey updates existing key cleanly while preserving others.
	if err := SaveConfigKey(cfgPath, "egress", "direct"); err != nil {
		t.Fatalf("SaveConfigKey update failed: %v", err)
	}
	if err := SaveConfigKey(cfgPath, "listen", "127.0.0.1:4999"); err != nil {
		t.Fatalf("SaveConfigKey append failed: %v", err)
	}

	// Load via LoadFromEnv with XDG_CONFIG_HOME / WEBTILE_SEARCH_CONFIG_FILE and env overrides.
	t.Setenv("WEBTILE_SEARCH_CONFIG_FILE", cfgPath)
	t.Setenv("WEBTILE_SEARCH_CREDENTIALS_FILE", filepath.Join(dir, "missing-creds.toml"))
	t.Setenv("WEBTILE_SEARCH_ALLOWED_HOSTS", "env1.local, env2.local")
	t.Setenv("WEBTILE_SEARCH_LOG_QUERIES", "false")
	t.Setenv("WEBTILE_SEARCH_SPILL_DIR", filepath.Join(dir, "env-spill"))
	t.Setenv("WEBTILE_SEARCH_MAX_BODY_MB", "12")
	t.Setenv("WEBTILE_SEARCH_CACHE_TTL_VERTICAL", "20m")

	loaded, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv failed: %v", err)
	}
	if loaded.Egress != EgressDirect {
		t.Fatalf("Egress = %q, want direct (from SaveConfigKey)", loaded.Egress)
	}
	if loaded.ListenAddr != "127.0.0.1:4999" {
		t.Fatalf("ListenAddr = %q, want 127.0.0.1:4999", loaded.ListenAddr)
	}
	if loaded.TLSProfile != TLSProfileFirefox || !loaded.AllowPrivate || loaded.CacheMB != 32 {
		t.Fatalf("config.toml values not applied: %+v", loaded)
	}
	if loaded.CacheTTLWeb != 10*time.Minute || loaded.DaemonIdle != 15*time.Minute {
		t.Fatalf("config.toml durations mismatch: web=%v idle=%v", loaded.CacheTTLWeb, loaded.DaemonIdle)
	}
	if !loaded.EnableGDELT || !loaded.MarginaliaPublic || loaded.GitHubTokenSrc != GitHubTokenSourceEnv || loaded.UpdateCheckEnv != "on" {
		t.Fatalf("config.toml flags mismatch: %+v", loaded)
	}
	if !reflect.DeepEqual(loaded.AllowedHosts, []string{"env1.local", "env2.local"}) {
		t.Fatalf("AllowedHosts = %v, want [env1.local env2.local]", loaded.AllowedHosts)
	}
	if loaded.LogQueries {
		t.Fatalf("expected WEBTILE_SEARCH_LOG_QUERIES=false to override config.toml")
	}
	if loaded.SpillDir != filepath.Join(dir, "env-spill") {
		t.Fatalf("SpillDir = %q", loaded.SpillDir)
	}
	if loaded.MaxBodyMB != 12 || loaded.CacheTTLVertical != 20*time.Minute {
		t.Fatalf("env overrides failed: maxBodyMB=%d ttlVert=%v", loaded.MaxBodyMB, loaded.CacheTTLVertical)
	}

	if runtime.GOOS != "windows" {
		// Symlinked config.toml must be refused.
		symCfg := filepath.Join(dir, "sym-config.toml")
		if err := os.Symlink(cfgPath, symCfg); err != nil {
			t.Fatal(err)
		}
		var dst Config
		if err := LoadConfigFile(&dst, symCfg); err == nil {
			t.Fatalf("expected symlinked config.toml to be refused")
		}
		if err := SaveConfigKey(symCfg, "egress", "direct"); err == nil {
			t.Fatalf("expected SaveConfigKey to refuse symlinked target")
		}
	}
}

func TestStackExchangeProvenanceFingerprintAndEmptyAllowedHosts(t *testing.T) {
	// P2-2: ConfiguredCredentialNames emits "stackexchange" matching Sources["stackexchange"].
	a := Default()
	a.Credentials.StackAppsKey = "se-key"
	a.Credentials.Sources = map[string]string{"stackexchange": "env"}
	names := a.Credentials.ConfiguredCredentialNames()
	if !reflect.DeepEqual(names, []string{"stackexchange"}) {
		t.Fatalf("ConfiguredCredentialNames = %v, want [stackexchange]", names)
	}
	if got := a.Credentials.SourceOf("stackexchange"); got != "env" {
		t.Fatalf("SourceOf(stackexchange) = %q, want env", got)
	}

	b := Default()
	b.Credentials.StackAppsKey = "se-key"
	b.Credentials.Sources = map[string]string{"stackexchange": "credentials.toml"}
	if a.SecurityFingerprint() == b.SecurityFingerprint() {
		t.Fatalf("changing StackAppsKey provenance must change SecurityFingerprint")
	}

	// P2-6: WEBTILE_SEARCH_ALLOWED_HOSTS="" clears allowed_hosts from config.toml.
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte("allowed_hosts = [\"fromfile.local\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WEBTILE_SEARCH_CONFIG_FILE", cfgPath)
	t.Setenv("WEBTILE_SEARCH_CREDENTIALS_FILE", filepath.Join(dir, "missing.toml"))
	t.Setenv("WEBTILE_SEARCH_ALLOWED_HOSTS", "")
	loaded, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv failed: %v", err)
	}
	if len(loaded.AllowedHosts) != 0 {
		t.Fatalf("expected empty WEBTILE_SEARCH_ALLOWED_HOSTS to clear config.toml allowed_hosts, got %v", loaded.AllowedHosts)
	}
}

func TestSaveConfigKeySymlinkedAncestorsAndDuplicateKeys(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// P2-3: duplicate keys are deduplicated when saving.
	dupCfg := filepath.Join(dir, "dup.toml")
	dupBody := "# header\negress = \"wireguard\"\nlisten = \"127.0.0.1:4244\"\negress = \"wireguard\"\n"
	if err := os.WriteFile(dupCfg, []byte(dupBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SaveConfigKey(dupCfg, "egress", "direct"); err != nil {
		t.Fatalf("SaveConfigKey on duplicate keys failed: %v", err)
	}
	raw, err := os.ReadFile(dupCfg) //nolint:gosec // test file
	if err != nil {
		t.Fatal(err)
	}
	if count := strings.Count(string(raw), "egress ="); count != 1 {
		t.Fatalf("expected exactly 1 egress line after SaveConfigKey, got %d in:\n%s", count, string(raw))
	}
	var parsed Config
	if err := LoadConfigFile(&parsed, dupCfg); err != nil {
		t.Fatalf("LoadConfigFile failed: %v", err)
	}
	if parsed.Egress != EgressDirect || parsed.ListenAddr != "127.0.0.1:4244" {
		t.Fatalf("unexpected parsed config after dedup save: %+v", parsed)
	}

	if runtime.GOOS == "windows" {
		return
	}

	// P2-3: symlinked ancestor directory must be refused both for existing nested dir and new deeper dir.
	realParent := filepath.Join(dir, "real-parent")
	realNested := filepath.Join(realParent, "nested")
	if err := os.MkdirAll(realNested, 0o700); err != nil {
		t.Fatal(err)
	}
	symParent := filepath.Join(dir, "sym-parent")
	if err := os.Symlink(realParent, symParent); err != nil {
		t.Fatal(err)
	}

	existingBehindSym := filepath.Join(symParent, "nested", "config.toml")
	if err := SaveConfigKey(existingBehindSym, "egress", "direct"); err == nil {
		t.Fatalf("expected SaveConfigKey to refuse existing dir behind symlink ancestor")
	}
	if _, err := os.Stat(filepath.Join(realNested, "config.toml")); !os.IsNotExist(err) {
		t.Fatalf("SaveConfigKey wrote file through symlinked ancestor")
	}

	newDeeperBehindSym := filepath.Join(symParent, "nested", "deeper", "config.toml")
	if err := SaveConfigKey(newDeeperBehindSym, "egress", "direct"); err == nil {
		t.Fatalf("expected SaveConfigKey to refuse new subdir under symlink ancestor")
	}
	if _, err := os.Stat(filepath.Join(realNested, "deeper")); !os.IsNotExist(err) {
		t.Fatalf("SaveConfigKey created directory through symlinked ancestor")
	}
}

func TestFeedsConfigValidationEnvAndFingerprint(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	tomlBody := "feeds_path = \"" + filepath.ToSlash(filepath.Join(dir, "custom-feeds.toml")) + "\"\n" +
		"enable_feeds = true\n" +
		"feeds_pack = \"tech\"\n"
	if err := os.WriteFile(cfgPath, []byte(tomlBody), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("WEBTILE_SEARCH_CONFIG_FILE", cfgPath)
	t.Setenv("WEBTILE_SEARCH_CREDENTIALS_FILE", filepath.Join(dir, "missing-creds.toml"))
	loaded, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv with feeds config failed: %v", err)
	}
	if !loaded.EnableFeeds || loaded.FeedsPack != "tech" || !strings.HasSuffix(loaded.FeedsPath, "custom-feeds.toml") {
		t.Fatalf("unexpected loaded feeds config: %+v", loaded)
	}
	if err := loaded.ValidateBase(); err != nil {
		t.Fatalf("ValidateBase failed on valid feeds config: %v", err)
	}

	// Env overrides take precedence over config.toml.
	envFeedsPath := filepath.Join(dir, "env-feeds.toml")
	t.Setenv("WEBTILE_SEARCH_FEEDS_PATH", envFeedsPath)
	t.Setenv("WEBTILE_SEARCH_ENABLE_FEEDS", "false")
	t.Setenv("WEBTILE_SEARCH_FEEDS_PACK", "tech,world")
	overridden, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv with feeds env overrides failed: %v", err)
	}
	if overridden.EnableFeeds || overridden.FeedsPack != "tech,world" || overridden.FeedsPath != envFeedsPath {
		t.Fatalf("unexpected overridden feeds config: %+v", overridden)
	}
	if err := overridden.ValidateBase(); err != nil {
		t.Fatalf("ValidateBase failed on tech,world pack: %v", err)
	}

	// Invalid feeds_pack must fail ValidateBase.
	bad := Default()
	bad.FeedsPack = "unknown-pack"
	if err := bad.ValidateBase(); err == nil {
		t.Fatal("expected ValidateBase to reject unknown feeds_pack")
	}

	// SecurityFingerprint reflects feeds configuration changes.
	base := Default()
	withPack := base
	withPack.FeedsPack = "tech"
	if base.SecurityFingerprint() == withPack.SecurityFingerprint() {
		t.Fatal("changing FeedsPack must alter SecurityFingerprint")
	}
}

func TestSearXNGURLsLayeringAndFingerprint(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	credPath := filepath.Join(dir, "credentials.toml")

	// 1. config.toml searxng_urls preserved when credentials.toml only sets another key.
	if err := os.WriteFile(cfgPath, []byte("searxng_urls = [\"http://127.0.0.1:8888\", \"http://10.0.0.5:8888\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credPath, []byte("github_token = \"ghp_tok\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WEBTILE_SEARCH_CONFIG_FILE", cfgPath)
	t.Setenv("WEBTILE_SEARCH_CREDENTIALS_FILE", credPath)

	loaded, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv failed: %v", err)
	}
	want := []string{"http://127.0.0.1:8888", "http://10.0.0.5:8888"}
	if !reflect.DeepEqual(loaded.Credentials.EffectiveSearXNGURLs(), want) {
		t.Fatalf("EffectiveSearXNGURLs = %v, want %v", loaded.Credentials.EffectiveSearXNGURLs(), want)
	}
	if loaded.Credentials.SourceOf("searxng") != "config.toml" {
		t.Fatalf("SourceOf(searxng) = %q, want config.toml", loaded.Credentials.SourceOf("searxng"))
	}
	if loaded.Credentials.SearXNGURL != "http://127.0.0.1:8888" {
		t.Fatalf("primary SearXNGURL = %q, want http://127.0.0.1:8888", loaded.Credentials.SearXNGURL)
	}

	// 2. credentials.toml searxng_urls overrides config.toml.
	if err := os.WriteFile(credPath, []byte("searxng_urls = [\"http://192.168.1.20:8888\", \"http://100.64.0.9:8888\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loadedCred, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv creds override failed: %v", err)
	}
	wantCred := []string{"http://192.168.1.20:8888", "http://100.64.0.9:8888"}
	if !reflect.DeepEqual(loadedCred.Credentials.EffectiveSearXNGURLs(), wantCred) {
		t.Fatalf("creds EffectiveSearXNGURLs = %v, want %v", loadedCred.Credentials.EffectiveSearXNGURLs(), wantCred)
	}
	if loadedCred.Credentials.SourceOf("searxng") != "credentials.toml" {
		t.Fatalf("SourceOf(searxng) = %q, want credentials.toml", loadedCred.Credentials.SourceOf("searxng"))
	}

	// 3. WEBTILE_SEARCH_SEARXNG_URLS env overrides files, and SecurityFingerprint reflects pool changes.
	t.Setenv("WEBTILE_SEARCH_SEARXNG_URLS", "http://127.0.0.1:8888, http://127.0.0.1:8889/")
	loadedEnv, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv env override failed: %v", err)
	}
	wantEnv := []string{"http://127.0.0.1:8888", "http://127.0.0.1:8889/"}
	if !reflect.DeepEqual(loadedEnv.Credentials.EffectiveSearXNGURLs(), wantEnv) {
		t.Fatalf("env EffectiveSearXNGURLs = %v, want %v", loadedEnv.Credentials.EffectiveSearXNGURLs(), wantEnv)
	}
	if loadedEnv.Credentials.SourceOf("searxng") != "env" {
		t.Fatalf("SourceOf(searxng) = %q, want env", loadedEnv.Credentials.SourceOf("searxng"))
	}

	single := Default()
	single.Credentials.SearXNGURL = "http://127.0.0.1:8888"
	single.Credentials.Sources = map[string]string{"searxng": "env"}
	if single.SecurityFingerprint() == loadedEnv.SecurityFingerprint() {
		t.Fatalf("adding a second SearXNG pool URL must change SecurityFingerprint")
	}
}
