package config

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestLoadFromEnvTreatsDefaultConfigUnderAFileAsAbsent covers a sandbox whose XDG_CONFIG_HOME points below a regular file.
// The default config and credentials paths then fail with ENOTDIR, which must mean "no file", not a fatal error.
func TestLoadFromEnvTreatsDefaultConfigUnderAFileAsAbsent(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		t.Skip("os.UserConfigDir follows XDG_CONFIG_HOME only on Linux and the BSDs")
	}
	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(file, ".config"))
	t.Setenv("WEBTILE_SEARCH_CONFIG_FILE", "")
	t.Setenv("WEBTILE_SEARCH_CREDENTIALS_FILE", "")
	if _, err := LoadFromEnv(); err != nil {
		t.Fatalf("LoadFromEnv with the default config under a regular file: %v, want no error", err)
	}
}

// TestLoadFromEnvKeepsErrorForExplicitConfigUnderAFile keeps reporting a mistake in an explicitly configured path.
func TestLoadFromEnvKeepsErrorForExplicitConfigUnderAFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows reports a path below a file as not found")
	}
	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WEBTILE_SEARCH_CONFIG_FILE", filepath.Join(file, "config.toml"))
	t.Setenv("WEBTILE_SEARCH_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "missing-creds.toml"))
	if _, err := LoadFromEnv(); err == nil {
		t.Fatal("LoadFromEnv with an explicit config path below a regular file: no error, want one")
	}
}
