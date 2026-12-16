package daemon

import (
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/webtile-oss/search/internal/config"
)

func overLongSocketPath() string {
	return "/" + strings.Repeat("s", config.MaxSocketPath(runtime.GOOS))
}

func TestRunRefusesASocketPathOverTheLimit(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows serves TCP only")
	}
	cfg := config.Default()
	cfg.ListenAddr = "off"
	cfg.SocketPath = overLongSocketPath()
	err := Run(t.Context(), cfg, http.NotFoundHandler(), nil)
	if err == nil || !strings.Contains(err.Error(), "longer than the") {
		t.Fatalf("Run() error = %v, want an error that names the socket path limit", err)
	}
}

func TestAttachOrStartRefusesASocketPathOverTheLimitBeforeSpawning(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows serves TCP only")
	}
	marker := filepath.Join(t.TempDir(), "started")
	exe := filepath.Join(t.TempDir(), "fake-daemon")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\necho started >> '"+marker+"'\n"), 0o700); err != nil { //nolint:gosec // G306: the fake binary has to be executable.
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.ListenAddr = "off"
	cfg.SocketPath = overLongSocketPath()
	_, err := AttachOrStart(t.Context(), cfg, exe)
	if err == nil || !strings.Contains(err.Error(), "longer than the") {
		t.Fatalf("AttachOrStart() error = %v, want an error that names the socket path limit", err)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("AttachOrStart() started a daemon for a socket path that cannot bind")
	}
}
