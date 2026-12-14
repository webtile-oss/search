package daemon

import (
	"context"
	"errors"
	"flag"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/webtile-oss/search/internal/client"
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
		autoStarted := fs.Bool("auto-started", false, "")
		_ = fs.Parse(os.Args[2:])

		cfg, err := config.LoadFromEnv()
		if err != nil {
			os.Exit(2)
		}
		cfg.ListenAddr = *listen
		cfg.SocketPath = *socket
		cfg.DaemonIdle = *idle

		reportedVersion := version.Version
		if v := os.Getenv("GO_DAEMON_TEST_VERSION"); v != "" {
			reportedVersion = v
		}
		svc := &fakeService{
			readiness: engine.ReadinessInfo{
				Ready:                  true,
				Version:                reportedVersion,
				EgressMode:             string(cfg.Egress),
				AllowPrivate:           cfg.AllowPrivate,
				CredentialsFingerprint: cfg.SecurityFingerprint(),
				AutoStarted:            *autoStarted,
			},
		}
		// Like the real binary, exit gracefully on SIGTERM. GO_DAEMON_TEST_NO_SHUTDOWN=1 simulates a
		// daemon from an earlier build without the shutdown route.
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
		defer stop()
		srv := NewServer(cfg)
		var opts []httpapi.Option
		if os.Getenv("GO_DAEMON_TEST_NO_SHUTDOWN") != "1" {
			opts = append(opts, httpapi.WithShutdown(stop))
		}
		h := httpapi.NewHandler(svc, cfg, nil, nil, srv.Touch, opts...)
		if err := srv.Serve(ctx, h); err != nil {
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

	dir := shortRunDir(t)
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // Intentionally testing insecure 0755 directory rejection.
		t.Fatalf("mkdir: %v", err)
	}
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

	// Version differences are decided by Decide, never by CheckCompatibility.
	verMismatch := matching
	verMismatch.Version = "1.2.4"
	if err := CheckCompatibility(cfg, verMismatch); err != nil {
		t.Fatalf("CheckCompatibility must ignore versions, got %v", err)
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

func TestLivenessDoesNotResetIdleShutdown(t *testing.T) {
	t.Parallel()

	sockDir := shortRunDir(t)
	sockPath := filepath.Join(sockDir, "live-idle.sock")
	cfg := config.Default()
	cfg.ListenAddr = "off"
	cfg.SocketPath = sockPath
	cfg.DaemonIdle = 120 * time.Millisecond

	svc := &fakeService{
		readiness: engine.ReadinessInfo{
			Ready:                  true,
			Version:                version.Version,
			EgressMode:             string(cfg.Egress),
			AllowPrivate:           cfg.AllowPrivate,
			CredentialsFingerprint: cfg.SecurityFingerprint(),
		},
	}

	readyCh := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- Run(t.Context(), cfg, httpapi.NewHandler(svc, cfg, nil, nil, nil), func(_ func()) {
			close(readyCh)
		})
	}()

	select {
	case <-readyCh:
	case err := <-done:
		t.Fatalf("Run exited before ready: %v", err)
	}

	c, err := client.NewUnix(sockPath, "")
	if err != nil {
		t.Fatalf("NewUnix: %v", err)
	}
	defer c.CloseIdleConnections()

	// Poll /health/liveness repeatedly with keep-alive connections; idle shutdown must still fire.
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		tick := time.NewTicker(25 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				_ = c.Liveness(t.Context())
			}
		}
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("idle shutdown returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("repeated GET /health/liveness kept idle daemon alive")
	}
}

func TestAttachOrStartFailsFastOn401Unauthorized(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("Unix socket test")
	}

	sockDir := shortRunDir(t)
	sockPath := filepath.Join(sockDir, "auth.sock")

	serverCfg := config.Default()
	serverCfg.ListenAddr = "off"
	serverCfg.SocketPath = sockPath
	serverCfg.DaemonIdle = 5 * time.Second
	serverCfg.AuthToken = "server-secret"

	svc := &fakeService{
		readiness: engine.ReadinessInfo{
			Ready:                  true,
			Version:                version.Version,
			EgressMode:             string(serverCfg.Egress),
			AllowPrivate:           serverCfg.AllowPrivate,
			CredentialsFingerprint: serverCfg.SecurityFingerprint(),
		},
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	readyCh := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, serverCfg, httpapi.NewHandler(svc, serverCfg, nil, nil, nil), func(_ func()) {
			close(readyCh)
		})
	}()

	select {
	case <-readyCh:
	case err := <-done:
		t.Fatalf("Run exited before ready: %v", err)
	}

	clientCfg := serverCfg
	clientCfg.AuthToken = "wrong-token"

	start := time.Now()
	_, err := AttachOrStart(t.Context(), clientCfg, "/nonexistent-should-not-spawn")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected 401 UNAUTHORIZED error")
	}
	if code, ok := serr.CodeOf(err); !ok || code != serr.CodeUnauthorized {
		t.Fatalf("expected CodeUnauthorized, got %v", err)
	}
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("AttachOrStart took %v on 401 UNAUTHORIZED, want < 500ms fast-fail", elapsed)
	}

	cancel()
	<-done
}

func TestAttachOrStartRefusesUntrustedUnixSocketWithoutSpawning(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket permissions test is Unix-only")
	}

	dir := shortRunDir(t)
	if err := os.MkdirAll(dir, 0o777); err != nil { //nolint:gosec // Intentional 0777 untrusted dir test.
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Chmod(dir, 0o777); err != nil { //nolint:gosec // Intentional 0777 untrusted dir test.
		t.Fatalf("chmod dir: %v", err)
	}
	sockPath := filepath.Join(dir, "bad.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer func() { _ = ln.Close() }()
	if err := os.Chmod(sockPath, 0o666); err != nil { //nolint:gosec // Intentional 0666 untrusted socket test.
		t.Fatalf("chmod sock: %v", err)
	}

	var received atomic.Int64
	go func() {
		for {
			conn, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			buf, _ := io.ReadAll(conn)
			received.Add(int64(len(buf)))
			_ = conn.Close()
		}
	}()

	cfg := config.Default()
	cfg.ListenAddr = "off"
	cfg.SocketPath = sockPath
	cfg.AuthToken = "bearer-secret-never-sent"

	_, err = AttachOrStart(t.Context(), cfg, "/nonexistent-should-not-spawn")
	if err == nil {
		t.Fatal("expected AttachOrStart to refuse untrusted socket")
	}
	if !client.IsUnreachable(err) {
		t.Fatalf("expected CodeDaemonUnavailable, got %v", err)
	}
	if n := received.Load(); n != 0 {
		t.Fatalf("untrusted socket received %d bytes, want 0", n)
	}
}

func TestScrubbedDaemonEnvDoesNotLeakFileCredentials(t *testing.T) {
	t.Setenv("WEBTILE_FOREIGN_VAR", "must-be-stripped")

	cfg := config.Default()
	cfg.ConfigPath = "/home/user/.config/webtile/search/config.toml"
	cfg.CredentialsPath = "/home/user/.config/webtile/search/credentials.toml"
	cfg.SpillDir = "/home/user/.cache/webtile/search/spill"
	cfg.CacheTTLVertical = 42 * time.Minute
	cfg.MaxBodyMB = 16
	cfg.AllowedHosts = []string{"custom.local"}
	cfg.LogQueries = true
	cfg.Credentials = config.Credentials{ //nolint:gosec // Intentional synthetic test fixture strings for env scrubbing test.
		ExaAPIKey:    "file-exa-secret",
		KagiAPIKey:   "env-kagi-secret",
		GitHubToken:  "ambient-gh-secret",
		BraveAPIKey:  "file-brave-secret",
		StackAppsKey: "env-stackapps-secret",
		Sources: map[string]string{
			"exa":           "credentials.toml",
			"kagi":          "env",
			"github":        "ambient_env",
			"brave_api":     "credentials.toml",
			"stackexchange": "env",
		},
	}

	env := scrubbedDaemonEnv(cfg)
	envMap := make(map[string]string, len(env))
	for _, entry := range env {
		k, v, ok := strings.Cut(entry, "=")
		if ok {
			envMap[k] = v
		}
	}

	if _, ok := envMap["WEBTILE_FOREIGN_VAR"]; ok {
		t.Fatal("WEBTILE_FOREIGN_VAR was not scrubbed")
	}
	if _, ok := envMap["WEBTILE_SEARCH_EXA_API_KEY"]; ok {
		t.Fatal("credentials.toml secret EXA_API_KEY leaked into daemon env")
	}
	if _, ok := envMap["WEBTILE_SEARCH_BRAVE_API_KEY"]; ok {
		t.Fatal("credentials.toml secret BRAVE_API_KEY leaked into daemon env")
	}
	if _, ok := envMap["WEBTILE_SEARCH_GITHUB_TOKEN"]; ok {
		t.Fatal("ambient_env GITHUB_TOKEN should not be injected as WEBTILE_SEARCH_GITHUB_TOKEN")
	}
	if got := envMap["WEBTILE_SEARCH_KAGI_API_KEY"]; got != "env-kagi-secret" {
		t.Fatalf("WEBTILE_SEARCH_KAGI_API_KEY = %q, want env-kagi-secret", got)
	}
	if got := envMap["WEBTILE_SEARCH_STACKAPPS_KEY"]; got != "env-stackapps-secret" {
		t.Fatalf("WEBTILE_SEARCH_STACKAPPS_KEY = %q, want env-stackapps-secret", got)
	}
	if got := envMap["WEBTILE_SEARCH_CONFIG_FILE"]; got != cfg.ConfigPath {
		t.Fatalf("WEBTILE_SEARCH_CONFIG_FILE = %q, want %q", got, cfg.ConfigPath)
	}
	if got := envMap["WEBTILE_SEARCH_CREDENTIALS_FILE"]; got != cfg.CredentialsPath {
		t.Fatalf("WEBTILE_SEARCH_CREDENTIALS_FILE = %q, want %q", got, cfg.CredentialsPath)
	}
	if got := envMap["WEBTILE_SEARCH_SPILL_DIR"]; got != cfg.SpillDir {
		t.Fatalf("WEBTILE_SEARCH_SPILL_DIR = %q, want %q", got, cfg.SpillDir)
	}
	if got := envMap["WEBTILE_SEARCH_CACHE_TTL_VERTICAL"]; got != "42m0s" {
		t.Fatalf("WEBTILE_SEARCH_CACHE_TTL_VERTICAL = %q, want 42m0s", got)
	}
	if got := envMap["WEBTILE_SEARCH_MAX_BODY_MB"]; got != "16" {
		t.Fatalf("WEBTILE_SEARCH_MAX_BODY_MB = %q, want 16", got)
	}
	if got := envMap["WEBTILE_SEARCH_ALLOWED_HOSTS"]; got != "custom.local" {
		t.Fatalf("WEBTILE_SEARCH_ALLOWED_HOSTS = %q, want custom.local", got)
	}
	if got := envMap["WEBTILE_SEARCH_LOG_QUERIES"]; got != "true" {
		t.Fatalf("WEBTILE_SEARCH_LOG_QUERIES = %q, want true", got)
	}

	// Empty AllowedHosts must still emit WEBTILE_SEARCH_ALLOWED_HOSTS= so daemon clears config.toml defaults.
	cfgEmptyHosts := cfg
	cfgEmptyHosts.AllowedHosts = nil
	envEmpty := scrubbedDaemonEnv(cfgEmptyHosts)
	if !slices.Contains(envEmpty, "WEBTILE_SEARCH_ALLOWED_HOSTS=") {
		t.Fatal("expected WEBTILE_SEARCH_ALLOWED_HOSTS= when AllowedHosts is empty")
	}
}

// TestIdleCountsWallClockTime checks that idle time also follows the wall clock, which keeps advancing while
// macOS sleeps (the monotonic clock does not), and that a request in flight still counts as busy.
func TestIdleCountsWallClockTime(t *testing.T) {
	t.Parallel()
	a := newActivity()
	a.touch()
	a.lastWall.Store(time.Now().Add(-2 * time.Hour).UnixNano())
	if got := a.idleFor(); got < 2*time.Hour {
		t.Fatalf("idleFor = %s, want at least the 2h the wall clock moved", got)
	}
	a.inFlight.Add(1)
	if got := a.idleFor(); got != 0 {
		t.Fatalf("idleFor with a request in flight = %s, want 0", got)
	}
}
