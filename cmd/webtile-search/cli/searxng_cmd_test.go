package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/webtile-oss/search/internal/searxnginit"
)

var testSecretRe = regexp.MustCompile(`secret_key:\s*"([0-9a-f]{64})"`)

func TestSearXNGInitCLIWorkflowForceAndNoSecretLeak(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "sx")

	var out, errOut bytes.Buffer
	code := Run(t.Context(), []string{"searxng", "init", "--dir", dir, "--port", "18888"}, nil, &out, &errOut, &fakeRuntime{})
	if code != ExitOK {
		t.Fatalf("searxng init = %d: %s", code, errOut.String())
	}

	settingsPath := filepath.Join(dir, "searxng", "settings.yml")
	settingsBytes, err := os.ReadFile(settingsPath) //nolint:gosec // Test artifact inside t.TempDir.
	if err != nil {
		t.Fatalf("ReadFile settings.yml: %v", err)
	}
	m := testSecretRe.FindStringSubmatch(string(settingsBytes))
	if len(m) != 2 {
		t.Fatalf("missing 64-hex secret_key in settings.yml")
	}
	secret := m[1]

	// Secret key MUST NEVER leak in stdout or stderr.
	if strings.Contains(out.String(), secret) || strings.Contains(errOut.String(), secret) {
		t.Fatalf("searxng init leaked secret_key to stdout/stderr")
	}
	for _, want := range []string{
		"docker compose -f",
		"WEBTILE_SEARCH_SEARXNG_URL=http://127.0.0.1:18888",
		`searxng_urls = ["http://127.0.0.1:18888"]`,
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("stdout missing %q:\n%s", want, out.String())
		}
	}

	if runtime.GOOS != "windows" {
		st, err := os.Lstat(settingsPath)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("settings.yml perm = %04o, want 0600", st.Mode().Perm())
		}
	}

	// Re-run without --force must fail cleanly.
	out.Reset()
	errOut.Reset()
	code = Run(t.Context(), []string{"searxng", "init", "--dir", dir}, nil, &out, &errOut, &fakeRuntime{})
	if code != ExitFailure || !strings.Contains(errOut.String(), "--force") {
		t.Fatalf("expected overwrite refusal (ExitFailure), got code=%d stderr=%q", code, errOut.String())
	}

	// Re-run with --force --with-valkey --json succeeds and returns structured JSON without secret.
	out.Reset()
	errOut.Reset()
	code = Run(t.Context(), []string{"searxng", "init", "--dir", dir, "--port", "18889", "--force", "--with-valkey", "--json"}, nil, &out, &errOut, &fakeRuntime{})
	if code != ExitOK {
		t.Fatalf("searxng init --force --with-valkey --json = %d: %s", code, errOut.String())
	}
	var res searxnginit.Result
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal JSON result: %v (%s)", err, out.String())
	}
	if !res.WithValkey || res.Port != 18889 || res.BaseURL != "http://127.0.0.1:18889" {
		t.Fatalf("unexpected JSON result: %+v", res)
	}
	newSettings, err := os.ReadFile(settingsPath) //nolint:gosec // Test artifact inside t.TempDir.
	if err != nil {
		t.Fatal(err)
	}
	if m2 := testSecretRe.FindStringSubmatch(string(newSettings)); len(m2) == 2 && strings.Contains(out.String(), m2[1]) {
		t.Fatalf("searxng init --json leaked secret_key")
	}

	// Unknown subcommand returns ExitUsage.
	out.Reset()
	errOut.Reset()
	if code := Run(t.Context(), []string{"searxng", "bogus"}, nil, &out, &errOut, &fakeRuntime{}); code != ExitUsage {
		t.Fatalf("unknown searxng subcommand = %d, want ExitUsage", code)
	}
}
