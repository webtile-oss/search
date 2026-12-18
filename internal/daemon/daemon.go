// Package daemon manages the shared webtile-search local daemon lifecycle,
// including Unix 0600 socket locking, loopback TCP fallback on Windows,
// idle auto-shutdown, security compatibility checks, and detached auto-start.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/webtile-oss/search/internal/brand"
	"github.com/webtile-oss/search/internal/client"
	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/httpapi"
	"github.com/webtile-oss/search/internal/serr"
	"github.com/webtile-oss/search/internal/version"
)

// ErrLocked reports that another process currently holds the daemon lock file.
var ErrLocked = errors.New("daemon: lock is held by another process")

// setupError reports that the daemon's directory, start lock or socket cannot be prepared on this machine. It is not a
// daemon that is unreachable or slow to start, so a command can serve its request without a daemon.
type setupError struct {
	err error
}

// Error returns the message of the failure that the setup met.
func (e *setupError) Error() string { return e.err.Error() }

// Unwrap returns the failure that the setup met.
func (e *setupError) Unwrap() error { return e.err }

// SetupError marks err as a failure to prepare the daemon's directory, start lock or socket. It is exported so that a caller
// that tests its fallback behavior can build the same error the daemon returns.
func SetupError(err error) error {
	return &setupError{err: err}
}

// IsSetupError reports whether err is, or wraps, a failure to prepare the daemon's directory, start lock or socket.
func IsSetupError(err error) bool {
	var se *setupError
	return errors.As(err, &se)
}

const (
	defaultDrainTimeout = 10 * time.Second
	readHeaderTimeout   = 10 * time.Second
	serverIdleTimeout   = 120 * time.Second
	maxHeaderBytes      = 64 << 10
	socketProbeTimeout  = 300 * time.Millisecond
	attachWaitTimeout   = 5 * time.Second
	probeTimeout        = 500 * time.Millisecond
	maxDaemonLogBytes   = 1 << 20
)

type activity struct {
	epoch    time.Time
	inFlight atomic.Int64
	lastNs   atomic.Int64
	// lastWall is the wall-clock time of the last activity in Unix nanoseconds. The monotonic clock does
	// not advance while macOS sleeps, so idle time is also measured on the wall clock.
	lastWall atomic.Int64
}

func newActivity() *activity {
	a := &activity{epoch: time.Now()}
	a.lastWall.Store(a.epoch.UnixNano())
	return a
}

func (a *activity) touch() {
	a.lastNs.Store(int64(time.Since(a.epoch)))
	a.lastWall.Store(time.Now().UnixNano())
}

func isLivenessRequest(r *http.Request) bool {
	return r.Method == http.MethodGet && r.URL != nil && r.URL.Path == "/health/liveness"
}

func (a *activity) wrap(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isLivenessRequest(r) {
			h.ServeHTTP(w, r)
			return
		}
		a.inFlight.Add(1)
		a.touch()
		defer func() {
			a.touch()
			a.inFlight.Add(-1)
		}()
		h.ServeHTTP(w, r)
	})
}

// idleFor returns how long the daemon has had no request in flight: the larger of the monotonic and the
// wall-clock measurement, so time a sleeping laptop spent suspended counts as idle.
func (a *activity) idleFor() time.Duration {
	if a.inFlight.Load() > 0 {
		return 0
	}
	mono := time.Since(a.epoch) - time.Duration(a.lastNs.Load())
	wall := time.Since(time.Unix(0, a.lastWall.Load())) // no monotonic reading: wall clock
	return max(mono, wall)
}

// Server runs the shared local daemon HTTP/Unix listeners and manages idle shutdown.
type Server struct {
	cfg    config.Config
	logger *slog.Logger
	act    *activity

	mu         sync.RWMutex
	tcpAddr    string
	socketPath string
}

// NewServer constructs a Server configured by cfg.
func NewServer(cfg config.Config) *Server {
	return &Server{
		cfg:    cfg,
		logger: slog.Default(),
		act:    newActivity(),
	}
}

// Touch resets the daemon's idle shutdown timer. Safe for concurrent use as an httpapi activity callback.
func (s *Server) Touch() {
	s.act.touch()
}

// TCPAddr returns the bound TCP listener address once serving has started, or "".
func (s *Server) TCPAddr() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.tcpAddr
}

// SocketPath returns the bound Unix socket path once serving has started, or "".
func (s *Server) SocketPath() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.socketPath
}

// Run validates cfg, starts a Server serving handler, invokes onTouchReady(Touch) when listeners
// are ready, and blocks until ctx is canceled, the idle timer expires, or a fatal listener error occurs.
func Run(ctx context.Context, cfg config.Config, handler http.Handler, onTouchReady func(touch func())) error {
	return NewServer(cfg).serve(ctx, handler, onTouchReady)
}

// Serve validates the configuration and runs the daemon listeners until shutdown.
func (s *Server) Serve(ctx context.Context, handler http.Handler) error {
	return s.serve(ctx, handler, nil)
}

func (s *Server) serve(ctx context.Context, handler http.Handler, onTouchReady func(touch func())) error {
	if handler == nil {
		return serr.New(serr.CodeInvalidRequest, "daemon: handler is nil")
	}

	cfg := s.cfg
	if !supportsUnixSockets && (cfg.ListenAddr == "" || isListenOff(cfg.ListenAddr)) {
		cfg.ListenAddr = brand.DefaultListenAddr
	}
	if err := cfg.Validate(); err != nil {
		return err
	}

	listenTCP := cfg.ListenAddr != "" && !isListenOff(cfg.ListenAddr)
	unixPath := ""
	if supportsUnixSockets && cfg.SocketPath != "" {
		unixPath = cfg.SocketPath
	}
	if !listenTCP && unixPath == "" {
		return serr.New(serr.CodeInvalidRequest, "daemon: no TCP or Unix listener configured")
	}

	var releaseLock func() error
	var unixLn net.Listener
	if unixPath != "" {
		var err error
		unixLn, releaseLock, err = acquireAndListenUnix(unixPath)
		if err != nil {
			return err
		}
		defer func() {
			_ = os.Remove(unixPath)
			if releaseLock != nil {
				_ = releaseLock()
			}
		}()
	}

	var tcpLn net.Listener
	if listenTCP {
		var err error
		tcpLn, err = net.Listen("tcp", cfg.ListenAddr)
		if err != nil {
			if unixLn != nil {
				_ = unixLn.Close()
			}
			return fmt.Errorf("daemon: listen on %s: %w", cfg.ListenAddr, err)
		}
	}

	s.mu.Lock()
	if tcpLn != nil {
		s.tcpAddr = tcpLn.Addr().String()
	}
	s.socketPath = unixPath
	s.mu.Unlock()

	type endpoint struct {
		srv *http.Server
		ln  net.Listener
	}
	var endpoints []endpoint
	if tcpLn != nil {
		endpoints = append(endpoints, endpoint{srv: s.newHTTPServer(handler), ln: tcpLn})
	}
	if unixLn != nil {
		endpoints = append(endpoints, endpoint{srv: s.newHTTPServer(handler), ln: unixLn})
	}

	serveErrs := make(chan error, len(endpoints))
	for _, ep := range endpoints {
		go func() {
			serveErrs <- ep.srv.Serve(ep.ln)
		}()
	}

	s.act.touch()
	if onTouchReady != nil {
		onTouchReady(s.Touch)
	}

	var idleTick <-chan time.Time
	if cfg.DaemonIdle > 0 {
		ticker := time.NewTicker(idleCheckInterval(cfg.DaemonIdle))
		defer ticker.Stop()
		idleTick = ticker.C
	}

	pending := len(endpoints)
	var runErr error
loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case <-idleTick:
			if s.act.idleFor() >= cfg.DaemonIdle {
				s.logger.Info("daemon idle timeout reached; shutting down", "idle", cfg.DaemonIdle)
				break loop
			}
		case err := <-serveErrs:
			pending--
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				runErr = fmt.Errorf("daemon: serve: %w", err)
			}
			break loop
		}
	}

	drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultDrainTimeout)
	defer cancel()

	var shutdownErr error
	for _, ep := range endpoints {
		if err := ep.srv.Shutdown(drainCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			_ = ep.srv.Close()
			shutdownErr = errors.Join(shutdownErr, err)
		}
	}
	for ; pending > 0; pending-- {
		<-serveErrs
	}

	if runErr != nil {
		return runErr
	}
	return shutdownErr
}

func (s *Server) newHTTPServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           s.act.wrap(httpapi.DrainRefusedBody(handler)),
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       serverIdleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(s.logger.Handler(), slog.LevelWarn),
	}
}

func acquireAndListenUnix(socketPath string) (net.Listener, func() error, error) {
	if err := config.CheckSocketPath(socketPath); err != nil {
		return nil, nil, serr.New(serr.CodeInvalidRequest, "daemon: "+err.Error())
	}
	if err := ensurePrivateDir(filepath.Dir(socketPath)); err != nil {
		return nil, nil, err
	}
	lockPath := socketPath + ".lock"
	release, err := AcquireLock(lockPath)
	if err != nil {
		if errors.Is(err, ErrLocked) {
			return nil, nil, serr.New(serr.CodeDaemonUnavailable, "daemon lock already held at "+lockPath)
		}
		return nil, nil, err
	}
	if err := clearStaleSocket(socketPath); err != nil {
		_ = release()
		return nil, nil, err
	}
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		_ = release()
		return nil, nil, fmt.Errorf("daemon: listen unix %s: %w", socketPath, err)
	}
	if err := os.Chmod(socketPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(socketPath)
		_ = release()
		return nil, nil, fmt.Errorf("daemon: chmod unix socket %s: %w", socketPath, err)
	}
	return ln, release, nil
}

func clearStaleSocket(socketPath string) error {
	info, err := os.Lstat(socketPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("daemon: inspect socket %s: %w", socketPath, err)
	}
	if info.Mode().Type() != fs.ModeSocket {
		return fmt.Errorf("daemon: %s exists and is not a socket", socketPath)
	}
	conn, dialErr := net.DialTimeout("unix", socketPath, socketProbeTimeout)
	if dialErr == nil {
		_ = conn.Close()
		return serr.New(serr.CodeDaemonUnavailable, "daemon already listening on "+socketPath)
	}
	if err := os.Remove(socketPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("daemon: remove stale socket %s: %w", socketPath, err)
	}
	return nil
}

// CheckCompatibility verifies that a running daemon's ReadinessInfo matches the caller's
// security-critical settings (M5). Version differences are handled by AttachOrStart; see
// ClassifyVersion and Decide.
func CheckCompatibility(expected config.Config, got engine.ReadinessInfo) error {
	if got.EgressMode != string(expected.Egress) {
		return serr.New(serr.CodeDaemonUnavailable, fmt.Sprintf("daemon egressMode %q does not match expected %q", got.EgressMode, expected.Egress))
	}
	if got.AllowPrivate != expected.AllowPrivate {
		return serr.New(serr.CodeDaemonUnavailable, fmt.Sprintf("daemon allowPrivate %t does not match expected %t", got.AllowPrivate, expected.AllowPrivate))
	}
	if got.CredentialsFingerprint != expected.SecurityFingerprint() {
		return serr.New(serr.CodeDaemonUnavailable, "daemon credentials/security fingerprint does not match expected config")
	}
	return nil
}

// AttachOrStart probes for an existing compatible daemon and returns a connected client.
// When no daemon is running and exePath is non-empty, it spawns a detached daemon with scrubbed
// WEBTILE_* environment variables and polls Readiness with backoff up to 5 seconds.
//
// An auto-started daemon running an older release or an unreleased build (see Decide) is stopped and
// replaced under the start lock, so an update takes effect on the next start instead of failing. Any
// other version difference attaches and logs a warning.
func AttachOrStart(ctx context.Context, cfg config.Config, exePath string) (*client.Client, error) {
	c, spawnArgs, startLockPath, err := resolveClientAndSpawn(cfg)
	if err != nil {
		return nil, err
	}

	if supportsUnixSockets && cfg.SocketPath != "" {
		if vErr := client.VerifyUnixSocket(cfg.SocketPath); vErr != nil && !errors.Is(vErr, fs.ErrNotExist) {
			c.CloseIdleConnections()
			return nil, SetupError(vErr)
		}
	}

	if info, probeErr := probeClient(ctx, c); probeErr == nil {
		if compatErr := CheckCompatibility(cfg, info); compatErr != nil {
			c.CloseIdleConnections()
			return nil, compatErr
		}
		if d := Decide(cfg, info, version.Version); d.Action != ActionReplace || exePath == "" {
			d.log()
			return c, nil
		}
	} else if !client.IsUnreachable(probeErr) {
		c.CloseIdleConnections()
		return nil, probeErr
	} else if exePath == "" {
		c.CloseIdleConnections()
		return nil, serr.Wrap(serr.CodeDaemonUnavailable, "daemon is not running", probeErr)
	}

	release, lockErr := AcquireLock(startLockPath)
	if errors.Is(lockErr, ErrLocked) {
		// Another process is starting the daemon, or stopping an outdated one first.
		if waitErr := waitForCompatible(ctx, c, cfg, replaceWaitTimeout); waitErr != nil {
			c.CloseIdleConnections()
			return nil, waitErr
		}
		return c, nil
	}
	if lockErr != nil {
		c.CloseIdleConnections()
		return nil, SetupError(lockErr)
	}
	defer func() { _ = release() }()

	if supportsUnixSockets && cfg.SocketPath != "" {
		if vErr := client.VerifyUnixSocket(cfg.SocketPath); vErr != nil && !errors.Is(vErr, fs.ErrNotExist) {
			c.CloseIdleConnections()
			return nil, SetupError(vErr)
		}
	}

	// Re-probe after acquiring startup lock in case another process finished starting it.
	if info, probeErr := probeClient(ctx, c); probeErr == nil {
		if compatErr := CheckCompatibility(cfg, info); compatErr != nil {
			c.CloseIdleConnections()
			return nil, compatErr
		}
		d := Decide(cfg, info, version.Version)
		if d.Action != ActionReplace {
			d.log()
			return c, nil
		}
		slog.Default().Info("replacing the auto-started daemon with this binary's version",
			"daemon_version", infoVersion(info), "binary_version", version.Version)
		if _, stopErr := stopRunning(ctx, cfg, c, StopResult{Running: true, Version: info.Version}); stopErr != nil {
			c.CloseIdleConnections()
			return nil, replaceFailure(d, stopErr)
		}
	} else if !client.IsUnreachable(probeErr) {
		c.CloseIdleConnections()
		return nil, probeErr
	}

	if err := spawnDetached(ctx, exePath, spawnArgs, scrubbedDaemonEnv(cfg), daemonLogPath(cfg)); err != nil {
		c.CloseIdleConnections()
		return nil, serr.Wrap(serr.CodeDaemonUnavailable, "failed to start daemon", err)
	}

	info, waitErr := waitForReady(ctx, c, attachWaitTimeout)
	if waitErr != nil {
		c.CloseIdleConnections()
		return nil, waitErr
	}
	if compatErr := CheckCompatibility(cfg, info); compatErr != nil {
		c.CloseIdleConnections()
		return nil, compatErr
	}
	return c, nil
}

func resolveClientAndSpawn(cfg config.Config) (*client.Client, []string, string, error) {
	idle := cfg.DaemonIdle
	if idle <= 0 {
		idle = 30 * time.Minute
	}
	if supportsUnixSockets && cfg.SocketPath != "" {
		if err := cfg.ValidateSocket(); err != nil {
			return nil, nil, "", err
		}
		c, err := client.NewUnix(cfg.SocketPath, cfg.AuthToken)
		if err != nil {
			return nil, nil, "", err
		}
		args := []string{
			"serve",
			"--listen", "off",
			"--socket", cfg.SocketPath,
			"--daemon-idle", idle.String(),
			"--auto-started",
		}
		return c, args, cfg.SocketPath + ".start.lock", nil
	}

	listenAddr := cfg.ListenAddr
	if listenAddr == "" || isListenOff(listenAddr) {
		listenAddr = brand.DefaultListenAddr
	}
	if !config.IsLoopbackListen(listenAddr) {
		return nil, nil, "", serr.New(serr.CodeInvalidRequest, "refusing to auto-start non-loopback daemon at "+listenAddr)
	}
	c, err := client.NewHTTP("http://"+listenAddr, cfg.AuthToken)
	if err != nil {
		return nil, nil, "", err
	}
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return nil, nil, "", fmt.Errorf("daemon: locate user cache dir: %w", err)
	}
	lockPath := brand.DirPath(cacheDir, "run", "daemon.start.lock")
	args := []string{
		"serve",
		"--listen", listenAddr,
		"--daemon-idle", idle.String(),
		"--auto-started",
	}
	return c, args, lockPath, nil
}

func probeClient(ctx context.Context, c *client.Client) (engine.ReadinessInfo, error) {
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	return c.ProbeReadiness(probeCtx)
}

func waitForReady(ctx context.Context, c *client.Client, maxWait time.Duration) (engine.ReadinessInfo, error) {
	deadline := time.NewTimer(maxWait)
	defer deadline.Stop()

	backoff := 20 * time.Millisecond
	const maxBackoff = 200 * time.Millisecond

	var lastErr error
	for {
		info, err := probeClient(ctx, c)
		if err == nil {
			return info, nil
		}
		if !client.IsUnreachable(err) {
			return engine.ReadinessInfo{}, err
		}
		lastErr = err

		wait := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			wait.Stop()
			return engine.ReadinessInfo{}, fmt.Errorf("daemon: wait canceled: %w", ctx.Err())
		case <-deadline.C:
			wait.Stop()
			return engine.ReadinessInfo{}, serr.Wrap(serr.CodeDaemonUnavailable, "timed out waiting for daemon readiness", lastErr)
		case <-wait.C:
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

func spawnDetached(ctx context.Context, exe string, args, env []string, logPath string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	out := io.Writer(io.Discard)
	if logPath != "" {
		f, err := openDaemonLog(logPath)
		if err == nil {
			defer func() { _ = f.Close() }()
			out = f
		}
	}

	cmd := exec.Command(exe, args...) //nolint:gosec // G204: exe is the current binary and args are fixed serve flags.
	cmd.Env = env
	cmd.Stdout = out
	cmd.Stderr = out
	cmd.SysProcAttr = detachedSysProcAttr()
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

func openDaemonLog(path string) (*os.File, error) {
	if err := ensurePrivateDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	if info, err := os.Stat(path); err == nil && info.Size() > maxDaemonLogBytes {
		_ = os.Truncate(path, 0)
	}
	return os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) //nolint:gosec // G304: log path is derived from user cache or socket dir.
}

func daemonLogPath(cfg config.Config) string {
	if cacheDir, err := os.UserCacheDir(); err == nil && cacheDir != "" {
		return brand.DirPath(cacheDir, "daemon.log")
	}
	if cfg.SocketPath != "" {
		return filepath.Join(filepath.Dir(cfg.SocketPath), "daemon.log")
	}
	return ""
}

// scrubbedDaemonEnv strips all WEBTILE_* variables from the inherited environment and
// re-injects only the explicit WEBTILE_SEARCH_* values needed by the spawned daemon.
func scrubbedDaemonEnv(cfg config.Config) []string {
	prefix := brand.ScrubEnvPrefix()
	base := os.Environ()
	out := make([]string, 0, len(base)+24)
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if !ok || strings.HasPrefix(strings.ToUpper(k), prefix) {
			continue
		}
		out = append(out, entry)
	}

	add := func(suffix, val string) {
		if val != "" {
			out = append(out, brand.EnvVar(suffix)+"="+val)
		}
	}
	add("AUTH_TOKEN", cfg.AuthToken)
	out = append(out, brand.EnvVar("ALLOWED_HOSTS")+"="+strings.Join(cfg.AllowedHosts, ","))
	add("CACHE_MB", strconv.Itoa(cfg.CacheMB))
	if cfg.CacheTTLWeb > 0 {
		add("CACHE_TTL", cfg.CacheTTLWeb.String())
	}
	add("CACHE_TTL_VERTICAL", cfg.CacheTTLVertical.String())
	if cfg.MaxBodyMB > 0 {
		add("MAX_BODY_MB", strconv.Itoa(cfg.MaxBodyMB))
	}
	add("SPILL_DIR", cfg.SpillDir)
	add("CONFIG_FILE", cfg.ConfigPath)
	add("GO_MEM_LIMIT", cfg.GoMemLimit)
	add("MAX_WEB", strconv.Itoa(cfg.MaxWeb))
	add("MAX_VERTICAL", strconv.Itoa(cfg.MaxVertical))
	add("MAX_PER_ENGINE", strconv.Itoa(cfg.MaxPerEngine))
	add("TLS_PROFILE", string(cfg.TLSProfile))
	add("ALLOW_PRIVATE", strconv.FormatBool(cfg.AllowPrivate))
	add("EGRESS", string(cfg.Egress))
	add("WG_CONFIG", cfg.WGConfigPath)
	add("CREDENTIALS_FILE", cfg.CredentialsPath)
	add("MARGINALIA_PUBLIC", strconv.FormatBool(cfg.MarginaliaPublic))
	add("ENABLE_GDELT", strconv.FormatBool(cfg.EnableGDELT))
	add("ENABLE_MWMBL", strconv.FormatBool(cfg.EnableMwmbl))
	add("ENABLE_FEEDS", strconv.FormatBool(cfg.EnableFeeds))
	add("FEEDS_PATH", cfg.FeedsPath)
	add("FEEDS_PACK", cfg.FeedsPack)
	add("CONTACT_EMAIL", cfg.ContactEmail)
	add("GITHUB_TOKEN_SOURCE", string(cfg.GitHubTokenSrc))
	add("LOG_LEVEL", cfg.LogLevel)
	add("LOG_QUERIES", strconv.FormatBool(cfg.LogQueries))
	add("UPDATE_CHECK", cfg.UpdateCheckEnv)

	// M5: Only forward explicit "env" credentials; secrets from 0600 credentials.toml are
	// reloaded from disk via WEBTILE_SEARCH_CREDENTIALS_FILE and never leaked into /proc/environ.
	addCred := func(suffix, sourceKey, val string) {
		if val != "" && cfg.Credentials.SourceOf(sourceKey) == "env" {
			add(suffix, val)
		}
	}
	addCred("GITHUB_TOKEN", "github", cfg.Credentials.GitHubToken)
	addCred("OPENALEX_API_KEY", "openalex", cfg.Credentials.OpenAlexAPIKey)
	addCred("MARGINALIA_API_KEY", "marginalia", cfg.Credentials.MarginaliaAPIKey)
	addCred("STACKAPPS_KEY", "stackexchange", cfg.Credentials.StackAppsKey)
	addCred("SEARXNG_URL", "searxng", cfg.Credentials.SearXNGURL)
	if len(cfg.Credentials.SearXNGURLs) > 0 {
		addCred("SEARXNG_URLS", "searxng", strings.Join(cfg.Credentials.SearXNGURLs, ","))
	}
	addCred("KAGI_API_KEY", "kagi", cfg.Credentials.KagiAPIKey)
	addCred("EXA_API_KEY", "exa", cfg.Credentials.ExaAPIKey)
	addCred("TAVILY_API_KEY", "tavily", cfg.Credentials.TavilyAPIKey)
	addCred("BRAVE_API_KEY", "brave_api", cfg.Credentials.BraveAPIKey)
	addCred("SERPER_API_KEY", "serper", cfg.Credentials.SerperAPIKey)
	addCred("PARALLEL_API_KEY", "parallel", cfg.Credentials.ParallelAPIKey)
	addCred("MOJEEK_API_KEY", "mojeek_api", cfg.Credentials.MojeekAPIKey)

	return out
}

func isListenOff(listen string) bool {
	return strings.EqualFold(strings.TrimSpace(listen), "off")
}

func idleCheckInterval(idle time.Duration) time.Duration {
	return min(max(idle/10, 5*time.Millisecond), time.Second)
}
