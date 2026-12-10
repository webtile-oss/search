package config

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestDefaultAndValidate(t *testing.T) {
	t.Parallel()
	cfg := Default()
	if cfg.TLSProfile != TLSProfileChrome {
		t.Fatalf("expected D2 default TLSProfileChrome, got %q", cfg.TLSProfile)
	}
	if cfg.MarginaliaPublic {
		t.Fatalf("expected D3 MarginaliaPublic false by default")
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
}

func TestLoadCredentialsFilePermissionsAndParsing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := filepath.Join(dir, "credentials.toml")
	content := "# comment\ngithub_token = \"ghp_test\"\nsearxng_url = 'http://127.0.0.1:8080'\n"
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	creds, err := LoadCredentialsFile(p)
	if err != nil {
		t.Fatalf("LoadCredentialsFile 0600 failed: %v", err)
	}
	if creds.GitHubToken != "ghp_test" || creds.SearXNGURL != "http://127.0.0.1:8080" {
		t.Fatalf("unexpected creds: %+v", creds)
	}

	if runtime.GOOS != "windows" {
		loose := filepath.Join(dir, "loose.toml")
		if err := os.WriteFile(loose, []byte(content), 0o644); err != nil { //nolint:gosec // Intentionally testing 0644 permission rejection.
			t.Fatal(err)
		}
		if _, err := LoadCredentialsFile(loose); err == nil {
			t.Fatalf("expected 0644 credentials file to be rejected")
		}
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
	if a.SecurityFingerprint() == c.SecurityFingerprint() {
		t.Fatalf("credential change must alter fingerprint")
	}
}
