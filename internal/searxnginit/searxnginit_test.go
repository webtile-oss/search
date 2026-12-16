package searxnginit

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

var secretKeyLineRe = regexp.MustCompile(`(?m)^  secret_key:\s*"([0-9a-f]{64})"$`)

func TestInitGeneratesHardenedBundleAndUniqueSecrets(t *testing.T) {
	t.Parallel()
	dir1 := filepath.Join(t.TempDir(), "bundle1")
	dir2 := filepath.Join(t.TempDir(), "bundle2")

	res1, err := Init(Options{Dir: dir1, Port: 8888})
	if err != nil {
		t.Fatalf("Init bundle1 failed: %v", err)
	}
	res2, err := Init(Options{Dir: dir2, Port: 9888})
	if err != nil {
		t.Fatalf("Init bundle2 failed: %v", err)
	}

	if res1.BaseURL != "http://127.0.0.1:8888" || res1.WithValkey {
		t.Fatalf("unexpected res1: %+v", res1)
	}
	if res2.BaseURL != "http://127.0.0.1:9888" {
		t.Fatalf("unexpected res2: %+v", res2)
	}

	compose1 := readTextFile(t, res1.ComposePath)
	settings1 := readTextFile(t, res1.SettingsPath)
	settings2 := readTextFile(t, res2.SettingsPath)

	assertBasicYAMLSanity(t, "compose.yml", compose1)
	assertBasicYAMLSanity(t, "settings.yml", settings1)

	// Loopback-only binding, pinned official image, Granian-safe capabilities & cache volume.
	for _, want := range []string{
		`image: ` + SearXNGImage,
		`"127.0.0.1:8888:8080"`,
		`./searxng:/etc/searxng:rw`,
		`searxng-cache:/var/cache/searxng:rw`,
		`- ALL`,
		`- CHOWN`,
		`- SETGID`,
		`- SETUID`,
		`- DAC_OVERRIDE`,
		`no-new-privileges:true`,
	} {
		if !strings.Contains(compose1, want) {
			t.Errorf("compose.yml missing %q:\n%s", want, compose1)
		}
	}
	if strings.Contains(compose1, "valkey:") {
		t.Errorf("default compose.yml without --with-valkey must not include valkey service")
	}

	// Tuned settings.yml assertions.
	for _, want := range []string{
		`use_default_settings: true`,
		`contact_url: "https://webtile.sh/search/"`,
		`- html`,
		`- json`,
		`limiter: false`,
		`url: false`,
		`request_timeout: 3.5`,
		`max_request_timeout: 6.0`,
		`- name: brave`,
		`- name: bing`,
		`- name: duckduckgo`,
		`- name: qwant`,
		`- name: brave.news`,
		`- name: bing news`,
		`- name: wikinews`,
		`- name: google`,
		`- name: startpage`,
		`- name: google news`,
	} {
		if !strings.Contains(settings1, want) {
			t.Errorf("settings.yml missing %q:\n%s", want, settings1)
		}
	}
	if strings.Contains(settings1, "remove:") {
		t.Errorf("settings.yml must not use broken engines remove: syntax")
	}

	// Unique 32-byte (64-hex) random secret_key per invocation.
	k1 := extractSecretKey(t, settings1)
	k2 := extractSecretKey(t, settings2)
	if k1 == k2 {
		t.Fatalf("two Init invocations produced identical secret_key %q", k1)
	}
	if _, err := hex.DecodeString(k1); err != nil || len(k1) != 64 {
		t.Fatalf("secret_key %q is not valid 64-char hex", k1)
	}

	// Strict 0600 permissions on settings.yml and compose.yml on Unix.
	if runtime.GOOS != "windows" {
		for _, p := range []string{res1.SettingsPath, res1.ComposePath} {
			st, err := os.Lstat(p)
			if err != nil {
				t.Fatalf("Lstat %s: %v", p, err)
			}
			if perm := st.Mode().Perm(); perm != 0o600 {
				t.Fatalf("%s mode = %04o, want 0600", p, perm)
			}
		}
	}
}

func TestInitWithValkeyOption(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "with-valkey")
	res, err := Init(Options{Dir: dir, Port: 18888, WithValkey: true})
	if err != nil {
		t.Fatalf("Init with Valkey failed: %v", err)
	}
	if !res.WithValkey || res.BaseURL != "http://127.0.0.1:18888" {
		t.Fatalf("unexpected result: %+v", res)
	}

	compose := readTextFile(t, res.ComposePath)
	settings := readTextFile(t, res.SettingsPath)
	assertBasicYAMLSanity(t, "compose.yml", compose)
	assertBasicYAMLSanity(t, "settings.yml", settings)

	for _, want := range []string{
		`valkey:`,
		`image: ` + ValkeyImage,
		`depends_on:`,
		`"127.0.0.1:18888:8080"`,
	} {
		if !strings.Contains(compose, want) {
			t.Errorf("valkey compose.yml missing %q:\n%s", want, compose)
		}
	}
	if !strings.Contains(settings, "limiter: true") || !strings.Contains(settings, `url: "valkey://valkey:6379/0"`) {
		t.Errorf("valkey settings.yml missing limiter: true or valkey url:\n%s", settings)
	}
}

func TestInitForceSafetyPortBoundsAndSymlinkRefusal(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "existing")
	res, err := Init(Options{Dir: dir, Port: 8888})
	if err != nil {
		t.Fatalf("first Init failed: %v", err)
	}
	origSettings := readTextFile(t, res.SettingsPath)

	// Refuses overwrite without --force and preserves original files byte-for-byte.
	if _, err := Init(Options{Dir: dir, Port: 8888, Force: false}); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("expected overwrite refusal mentioning --force, got %v", err)
	}
	if got := readTextFile(t, res.SettingsPath); got != origSettings {
		t.Fatalf("settings.yml was modified despite overwrite refusal")
	}

	// Succeeds with --force and rotates secret_key.
	resForce, err := Init(Options{Dir: dir, Port: 9001, Force: true})
	if err != nil {
		t.Fatalf("Init --force failed: %v", err)
	}
	newSettings := readTextFile(t, resForce.SettingsPath)
	if extractSecretKey(t, newSettings) == extractSecretKey(t, origSettings) {
		t.Fatalf("expected --force to generate a fresh secret_key")
	}

	// Rejects invalid port bounds.
	if _, err := Init(Options{Dir: filepath.Join(t.TempDir(), "badport"), Port: 70000}); err == nil {
		t.Fatalf("expected port 70000 to be rejected")
	}
	if _, err := Init(Options{Dir: filepath.Join(t.TempDir(), "negport"), Port: -1}); err == nil {
		t.Fatalf("expected negative port to be rejected")
	}

	if runtime.GOOS == "windows" {
		return
	}

	// Refuses symlinked target directory even with --force.
	root := t.TempDir()
	realDir := filepath.Join(root, "real")
	if err := os.MkdirAll(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	symDir := filepath.Join(root, "sym")
	if err := os.Symlink(realDir, symDir); err != nil {
		t.Fatal(err)
	}
	if _, err := Init(Options{Dir: symDir, Force: true}); err == nil {
		t.Fatalf("expected symlinked dir to be refused")
	}
}

func readTextFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // Test helper reading t.TempDir file.
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	return string(b)
}

func extractSecretKey(t *testing.T, settings string) string {
	t.Helper()
	m := secretKeyLineRe.FindStringSubmatch(settings)
	if len(m) != 2 {
		t.Fatalf("settings.yml missing valid 64-hex secret_key line:\n%s", settings)
	}
	return m[1]
}

func assertBasicYAMLSanity(t *testing.T, name, content string) {
	t.Helper()
	lines := strings.Split(content, "\n")
	for i, line := range lines {
		if strings.Contains(line, "\t") {
			t.Errorf("%s line %d contains tab character: %q", name, i+1, line)
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		leading := len(line) - len(strings.TrimLeft(line, " "))
		if leading%2 != 0 {
			t.Errorf("%s line %d has odd indentation (%d spaces): %q", name, i+1, leading, line)
		}
		if strings.Count(trimmed, `"`)%2 != 0 {
			t.Errorf("%s line %d has unbalanced double quotes: %q", name, i+1, line)
		}
		if !strings.HasPrefix(trimmed, "- ") && !strings.Contains(trimmed, ":") {
			t.Errorf("%s line %d is neither a YAML list item nor a key-value entry: %q", name, i+1, line)
		}
	}
}
