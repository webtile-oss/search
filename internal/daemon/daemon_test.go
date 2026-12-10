package daemon

import (
	"context"
	"errors"
	"flag"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/httpapi"
	"github.com/webtile-oss/search/internal/serr"
	"github.com/webtile-oss/search/internal/version"
)

type fakeService struct {
	readiness engine.ReadinessInfo
}

func (f *fakeService) Search(_ context.Context, q engine.Query) (engine.SearchResult, error) {
	return engine.SearchResult{Status: engine.VerdictOK, Query: q.Query}, nil
}

func (f *fakeService) SearchBatch(_ context.Context, req engine.BatchRequest) (engine.BatchResult, error) {
	return engine.BatchResult{Succeeded: len(req.Queries)}, nil
}

func (f *fakeService) Lookup(_ context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
	return engine.LookupResult{Status: engine.LookupStatusOK, Kind: req.Kind, Target: req.Target, SourceEngine: "github"}, nil
}

func (f *fakeService) Engines(_ context.Context, _ engine.Vertical) (engine.EnginesResult, error) {
	return engine.EnginesResult{Version: version.Version}, nil
}

func (f *fakeService) Readiness(_ context.Context) engine.ReadinessInfo {
	return f.readiness
}

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "serve" && os.Getenv("GO_DAEMON_TEST_HELPER") == "1" {
		if os.Getenv("WEBTILE_FOREIGN_LEAK") != "" {
			os.Exit(99)
		}
		fs := flag.NewFlagSet("serve", flag.ExitOnError)
		listen := fs.String("listen", "off", "")
		socket := fs.String("socket", "", "")
		idle := fs.Duration("daemon-idle", 2*time.Second, "")
		_ = fs.Parse(os.Args[2:])

		cfg, err := config.LoadFromEnv()
		if err != nil {
			os.Exit(2)
		}
		cfg.ListenAddr = *listen
		cfg.SocketPath = *socket
		cfg.DaemonIdle = *idle

		svc := &fakeService{
			readiness: engine.ReadinessInfo{
				Ready:                  true,
				Version:                version.Version,
				EgressMode:             string(cfg.Egress),
				AllowPrivate:           cfg.AllowPrivate,
				CredentialsFingerprint: cfg.SecurityFingerprint(),
			},
		}
		srv := NewServer(cfg)
		h := httpapi.NewHandler(svc, cfg, nil, nil, srv.Touch)
		if err := srv.Serve(context.Background(), h); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// shortRunDir creates a short temporary directory under $TMPDIR so Unix socket paths stay well
// below Linux's 108-byte sun_path limit.
func shortRunDir(t *testing.T) string {
	t.Helper()
	base, err := os.MkdirTemp("", "wt")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	return filepath.Join(base, "r")
}

func TestUnixSocketPermsAndClientRoundTrip(t *testing.T) {
	t.Parallel()

	sockDir := shortRunDir(t)
	sockPath := filepath.Join(sockDir, "d.sock")

	cfg := config.Default()
	cfg.ListenAddr = "off"
	cfg.SocketPath = sockPath
	cfg.DaemonIdle = 5 * time.Second
	cfg.AuthToken = "daemon-secret"

	svc := &fakeService{
		readiness: engine.ReadinessInfo{
			Ready:                  true,
			Version:                version.Version,
			EgressMode:             string(cfg.Egress),
			AllowPrivate:           cfg.AllowPrivate,
			CredentialsFingerprint: cfg.SecurityFingerprint(),
		},
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	readyCh := make(chan struct{})
	errCh := make(chan error, 1)
	h := httpapi.NewHandler(svc, cfg, nil, nil, nil)
	go func() {
		errCh <- Run(ctx, cfg, h, func(_ func()) {
			close(readyCh)
		})
	}()

	select {
	case <-readyCh:
	case err := <-errCh:
		t.Fatalf("Run exited before ready: %v", err)
	}

	// Verify 0700 parent dir and 0600 socket permissions.
	dirInfo, err := os.Stat(sockDir)
	if err != nil {
		t.Fatalf("stat sockDir: %v", err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("sockDir perm = %04o, want 0700", dirInfo.Mode().Perm())
	}
	sockInfo, err := os.Stat(sockPath)
	if err != nil {
		t.Fatalf("stat sockPath: %v", err)
	}
	if sockInfo.Mode().Perm() != 0o600 {
		t.Fatalf("sockPath perm = %04o, want 0600", sockInfo.Mode().Perm())
	}

	c, err := AttachOrStart(t.Context(), cfg, "")
	if err != nil {
		t.Fatalf("AttachOrStart existing unix daemon: %v", err)
	}
	defer c.CloseIdleConnections()

	sr, err := c.Search(t.Context(), engine.Query{Query: "daemon round trip"})
	if err != nil {
		t.Fatalf("Search via attached client: %v", err)
	}
	if sr.Query != "daemon round trip" || sr.Status != engine.VerdictOK {
		t.Fatalf("unexpected SearchResult: %+v", sr)
	}

	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("Run shutdown error: %v", err)
	}
	if _, err := os.Stat(sockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected socket file to be cleaned up on exit, got err=%v", err)
	}
}

func TestIdleShutdown(t *testing.T) {
	t.Parallel()

	sockPath := filepath.Join(shortRunDir(t), "idle.sock")
	cfg := config.Default()
	cfg.ListenAddr = "off"
	cfg.SocketPath = sockPath
	cfg.DaemonIdle = 80 * time.Millisecond

	svc := &fakeService{
		readiness: engine.ReadinessInfo{
			Ready:                  true,
			Version:                version.Version,
			EgressMode:             string(cfg.Egress),
			AllowPrivate:           cfg.AllowPrivate,
			CredentialsFingerprint: cfg.SecurityFingerprint(),
		},
	}

	done := make(chan error, 1)
	go func() {
		done <- Run(t.Context(), cfg, httpapi.NewHandler(svc, cfg, nil, nil, nil), nil)
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("idle shutdown returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("daemon did not shut down on idle timeout")
	}
}

func TestTouchResetsIdleShutdownTimer(t *testing.T) {
	t.Parallel()

	sockPath := filepath.Join(shortRunDir(t), "touch.sock")
	cfg := config.Default()
	cfg.ListenAddr = "off"
	cfg.SocketPath = sockPath
	cfg.DaemonIdle = 120 * time.Millisecond

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	touchCh := make(chan func(), 1)
	errCh := make(chan error, 1)
	go func() {
		errCh <- Run(ctx, cfg, httpapi.NewHandler(&fakeService{}, cfg, nil, nil, nil), func(touch func()) {
			touchCh <- touch
		})
	}()

	var touch func()
	select {
	case touch = <-touchCh:
	case err := <-errCh:
		t.Fatalf("Run exited before ready: %v", err)
	}

	for range 4 {
		time.Sleep(60 * time.Millisecond)
		touch()
	}

	// Daemon must still be running after 240ms (> 120ms DaemonIdle) thanks to Touch().
	select {
	case err := <-errCh:
		t.Fatalf("daemon exited early despite Touch(): %v", err)
	default:
	}

	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("Run shutdown error: %v", err)
	}
}

func TestLockContentionAndStaleSocketRemoval(t *testing.T) {
	t.Parallel()

	runDir := shortRunDir(t)
	lockPath := filepath.Join(runDir, "test.lock")

	release1, err := AcquireLock(lockPath)
	if err != nil {
		t.Fatalf("first AcquireLock failed: %v", err)
	}
	if _, err := AcquireLock(lockPath); !errors.Is(err, ErrLocked) {
		t.Fatalf("second AcquireLock = %v, want ErrLocked", err)
	}
	if err := release1(); err != nil {
		t.Fatalf("release1: %v", err)
	}
	release2, err := AcquireLock(lockPath)
	if err != nil {
		t.Fatalf("AcquireLock after release failed: %v", err)
	}
	_ = release2()

	// Create a stale socket file (listen then close without removing file).
	staleSock := filepath.Join(runDir, "stale.sock")
	ln, err := net.Listen("unix", staleSock)
	if err != nil {
		t.Fatalf("listen stale: %v", err)
	}
	if ul, ok := ln.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}
	_ = ln.Close()

	cfg := config.Default()
	cfg.ListenAddr = "off"
	cfg.SocketPath = staleSock
	cfg.DaemonIdle = 50 * time.Millisecond

	if err := Run(t.Context(), cfg, httpapi.NewHandler(&fakeService{}, cfg, nil, nil, nil), nil); err != nil {
		t.Fatalf("Run should recover stale socket, got %v", err)
	}
}

func TestRefusesNonPrivateSocketDir(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // Intentionally testing insecure directory rejection.
		t.Fatalf("chmod: %v", err)
	}
	cfg := config.Default()
	cfg.ListenAddr = "off"
	cfg.SocketPath = filepath.Join(dir, "d.sock")
	if err := Run(t.Context(), cfg, httpapi.NewHandler(&fakeService{}, cfg, nil, nil, nil), nil); err == nil {
		t.Fatal("expected Run to refuse 0755 socket parent directory")
	}
}

func TestCheckCompatibilityMismatchRefusal(t *testing.T) {
	cfg := config.Default()
	cfg.Egress = config.EgressDirect
	cfg.AllowPrivate = false
	cfg.Credentials.KagiAPIKey = "kagi-secret"

	matching := engine.ReadinessInfo{
		Ready:                  true,
		Version:                version.Version,
		EgressMode:             string(config.EgressDirect),
		AllowPrivate:           false,
		CredentialsFingerprint: cfg.SecurityFingerprint(),
	}
	if err := CheckCompatibility(cfg, matching); err != nil {
		t.Fatalf("expected matching ReadinessInfo to pass: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*engine.ReadinessInfo)
	}{
		{"egress mismatch", func(r *engine.ReadinessInfo) { r.EgressMode = "wireguard" }},
		{"allowPrivate mismatch", func(r *engine.ReadinessInfo) { r.AllowPrivate = true }},
		{"fingerprint mismatch", func(r *engine.ReadinessInfo) { r.CredentialsFingerprint = "deadbeef" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := matching
			tc.mutate(&got)
			err := CheckCompatibility(cfg, got)
			if code, ok := serr.CodeOf(err); !ok || code != serr.CodeDaemonUnavailable {
				t.Fatalf("expected DAEMON_UNAVAILABLE for %s, got %v", tc.name, err)
			}
		})
	}

	// Verify non-dev version mismatch triggers refusal.
	origVersion := version.Version
	version.Version = "1.2.3"
	defer func() { version.Version = origVersion }()

	verMismatch := matching
	verMismatch.CredentialsFingerprint = cfg.SecurityFingerprint()
	verMismatch.Version = "1.2.4"
	if code, ok := serr.CodeOf(CheckCompatibility(cfg, verMismatch)); !ok || code != serr.CodeDaemonUnavailable {
		t.Fatalf("expected DAEMON_UNAVAILABLE on non-dev version mismatch, got %v", code)
	}
}

func TestAttachOrStartSpawnsDetachedAndScrubsEnv(t *testing.T) {
	runDir := shortRunDir(t)
	t.Setenv("XDG_CACHE_HOME", runDir)
	t.Setenv("GO_DAEMON_TEST_HELPER", "1")
	t.Setenv("WEBTILE_FOREIGN_LEAK", "must-be-scrubbed")

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	cfg := config.Default()
	cfg.ListenAddr = "off"
	cfg.SocketPath = filepath.Join(runDir, "auto.sock")
	cfg.DaemonIdle = 200 * time.Millisecond
	cfg.AuthToken = "auto-token"

	c, err := AttachOrStart(t.Context(), cfg, exe)
	if err != nil {
		t.Fatalf("AttachOrStart spawn failed: %v", err)
	}

	sr, err := c.Search(t.Context(), engine.Query{Query: "spawned daemon search"})
	if err != nil {
		c.CloseIdleConnections()
		t.Fatalf("Search against spawned daemon: %v", err)
	}
	if sr.Query != "spawned daemon search" {
		c.CloseIdleConnections()
		t.Fatalf("unexpected SearchResult: %+v", sr)
	}

	// Verify scrubbedDaemonEnv removes WEBTILE_* vars except explicit WEBTILE_SEARCH_*.
	env := scrubbedDaemonEnv(cfg)
	for _, entry := range env {
		if strings.HasPrefix(entry, "WEBTILE_FOREIGN_LEAK=") {
			c.CloseIdleConnections()
			t.Fatalf("scrubbedDaemonEnv failed to strip WEBTILE_FOREIGN_LEAK")
		}
	}

	// Ensure a second AttachOrStart attaches to the running daemon instead of failing.
	c2, err := AttachOrStart(t.Context(), cfg, exe)
	if err != nil {
		c.CloseIdleConnections()
		t.Fatalf("second AttachOrStart failed: %v", err)
	}
	c2.CloseIdleConnections()
	c.CloseIdleConnections()

	// Wait for the spawned daemon to exit on its idle timeout before cleanup.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(cfg.SocketPath); errors.Is(err, os.ErrNotExist) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("spawned daemon did not exit on idle timeout within 3s")
}
