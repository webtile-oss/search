// Package app wires all webtile-search subsystems via explicit dependency injection
// and implements cli.Runtime for standalone, daemon, HTTP, and MCP execution.
package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/webtile-oss/search/cmd/webtile-search/cli"
	"github.com/webtile-oss/search/internal/brand"
	"github.com/webtile-oss/search/internal/cache"
	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/daemon"
	"github.com/webtile-oss/search/internal/egress"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/engines/byok"
	"github.com/webtile-oss/search/internal/engines/vertical"
	"github.com/webtile-oss/search/internal/engines/web"
	"github.com/webtile-oss/search/internal/httpapi"
	"github.com/webtile-oss/search/internal/httpclient"
	"github.com/webtile-oss/search/internal/mcpserver"
	"github.com/webtile-oss/search/internal/metrics"
	"github.com/webtile-oss/search/internal/pipeline"
	"github.com/webtile-oss/search/internal/scheduler"
	"github.com/webtile-oss/search/internal/service"
	"github.com/webtile-oss/search/internal/updatecheck"
	"github.com/webtile-oss/search/internal/urlnorm"
	"github.com/webtile-oss/search/internal/version"
)

// Stack holds a fully wired in-process Webtile Search subsystem tree.
type Stack struct {
	Service  engine.Service
	Pipeline *pipeline.Pipeline
	Metrics  *metrics.Registry
	Notifier *updatecheck.Notifier
	HTTP     engine.HTTPDoer
	Egress   engine.EgressController
	Logger   *slog.Logger

	closeOnce sync.Once
	closeFn   func()
}

// Close releases network pools, egress tunnels, and background resources cleanly.
func (s *Stack) Close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		if s.closeFn != nil {
			s.closeFn()
		}
	})
}

// StackOption customizes BuildLocalStack (primarily for testing and custom rerankers).
type StackOption func(*stackOptions)

type stackOptions struct {
	httpDoer   engine.HTTPDoer
	reranker   engine.Reranker
	logOut     io.Writer
	statePath  string
	lookPathFn func(string) (string, error)

	blockStatePath string
}

// WithHTTPDoer injects a custom engine.HTTPDoer (for offline tests or custom transports).
func WithHTTPDoer(doer engine.HTTPDoer) StackOption {
	return func(o *stackOptions) { o.httpDoer = doer }
}

// WithReranker injects a custom pluggable engine.Reranker into the fusion pipeline.
func WithReranker(r engine.Reranker) StackOption {
	return func(o *stackOptions) { o.reranker = r }
}

// WithLogWriter directs structured logs to w (defaults to os.Stderr).
func WithLogWriter(w io.Writer) StackOption {
	return func(o *stackOptions) { o.logOut = w }
}

// WithBlockStatePath overrides where blocked-engine cooldowns are persisted.
func WithBlockStatePath(path string) StackOption {
	return func(o *stackOptions) { o.blockStatePath = path }
}

// WithUpdateStatePath overrides the persisted update-check state path.
func WithUpdateStatePath(path string) StackOption {
	return func(o *stackOptions) { o.statePath = path }
}

// WithLookPath overrides sibling binary PATH lookup in Engines().
func WithLookPath(fn func(string) (string, error)) StackOption {
	return func(o *stackOptions) { o.lookPathFn = fn }
}

// BuildLocalStack constructs an in-process search service stack from cfg.
func BuildLocalStack(ctx context.Context, cfg config.Config, opts ...StackOption) (*Stack, error) {
	if err := cfg.ValidateBase(); err != nil {
		return nil, err
	}
	applyGoMemLimit(cfg.GoMemLimit)

	var o stackOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	if o.logOut == nil {
		o.logOut = os.Stderr
	}
	logger := newLogger(o.logOut, cfg.LogLevel)

	var eg engine.EgressController
	var httpClient *httpclient.Client
	doer := o.httpDoer
	if doer == nil {
		var err error
		eg, err = egress.NewController(ctx, cfg, logger)
		if err != nil {
			return nil, err
		}
		httpClient, err = httpclient.NewContext(ctx, cfg, eg, httpclient.WithVersion(version.Version))
		if err != nil {
			_ = eg.Close()
			return nil, err
		}
		doer = httpClient
	}

	reg := metrics.New()
	norm := urlnorm.New()
	memCache := cache.New(int64(cfg.CacheMB) * 1024 * 1024)
	blockStatePath := o.blockStatePath
	if blockStatePath == "" && o.httpDoer == nil {
		// Real network stacks share blocked-engine cooldowns across processes; injected
		// test doers stay in memory unless a test sets the path explicitly.
		if cacheDir, err := os.UserCacheDir(); err == nil {
			blockStatePath = brand.DirPath(cacheDir, "engine-blocks.json")
		}
	}
	sched := scheduler.New(
		cfg.MaxWeb,
		cfg.MaxVertical,
		cfg.MaxPerEngine,
		scheduler.WithMetrics(reg),
		scheduler.WithBlockStatePath(blockStatePath),
	)

	var allEngines []engine.Engine
	allEngines = append(allEngines, vertical.RegisterAll(doer, cfg)...)
	allEngines = append(allEngines, web.RegisterAll(doer, cfg)...)
	allEngines = append(allEngines, byok.RegisterAll(doer, cfg)...)

	var pipeOpts []pipeline.Option
	if o.lookPathFn != nil {
		pipeOpts = append(pipeOpts, pipeline.WithLookPath(o.lookPathFn))
	}
	pipe := pipeline.New(cfg, allEngines, norm, memCache, sched, reg, o.reranker, pipeOpts...)
	loggedSvc := service.NewLoggingService(pipe, cfg, logger)

	statePath := o.statePath
	if statePath == "" {
		if p, err := updatecheck.SettingPath(); err == nil {
			statePath = p
		}
	}
	exePath, _ := os.Executable()
	notifier := updatecheck.NewNotifier(updatecheck.Options{
		StatePath:      statePath,
		EnvValue:       cfg.UpdateCheckEnv,
		CurrentVersion: version.Version,
		HTTP:           doer,
		ExePath:        exePath,
		Repo:           brand.Repo,
		ProductsURL:    brand.ProductsCatalogURL,
		Logger:         logger,
	})

	st := &Stack{
		Service:  loggedSvc,
		Pipeline: pipe,
		Metrics:  reg,
		Notifier: notifier,
		HTTP:     doer,
		Egress:   eg,
		Logger:   logger,
		closeFn: func() {
			if httpClient != nil {
				httpClient.Close()
			}
			if eg != nil {
				_ = eg.Close()
			}
			if c, ok := o.httpDoer.(io.Closer); ok {
				_ = c.Close()
			}
		},
	}
	return st, nil
}

// RuntimeOption configures optional overrides on Runtime (primarily for offline testing).
type RuntimeOption func(*Runtime)

// WithRuntimeHTTPDoer injects a custom engine.HTTPDoer for Runtime standalone, MCP, and update-check calls.
func WithRuntimeHTTPDoer(doer engine.HTTPDoer) RuntimeOption {
	return func(r *Runtime) { r.httpDoer = doer }
}

// WithRuntimeUpdateStatePath overrides the persisted update-check state path used by Runtime.
func WithRuntimeUpdateStatePath(path string) RuntimeOption {
	return func(r *Runtime) { r.updateStatePath = path }
}

// Runtime implements cli.Runtime backed by the real Webtile Search subsystems.
type Runtime struct {
	ExePath         string
	LogOut          io.Writer
	httpDoer        engine.HTTPDoer
	updateStatePath string
}

var _ cli.Runtime = (*Runtime)(nil)

// NewRuntime returns a Runtime wired to the current executable path and stderr logging.
func NewRuntime() *Runtime {
	exe, _ := os.Executable()
	return &Runtime{
		ExePath: exe,
		LogOut:  os.Stderr,
	}
}

// NewRuntimeWithOptions returns a Runtime configured with optional overrides.
func NewRuntimeWithOptions(opts ...RuntimeOption) *Runtime {
	r := NewRuntime()
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	return r
}

func (r *Runtime) stackOptions() []StackOption {
	opts := []StackOption{WithLogWriter(r.logWriter())}
	if r.httpDoer != nil {
		opts = append(opts, WithHTTPDoer(r.httpDoer))
	}
	if r.updateStatePath != "" {
		opts = append(opts, WithUpdateStatePath(r.updateStatePath))
	}
	return opts
}

// GetService returns either an in-process standalone Service or a shared local daemon IPC client.
func (r *Runtime) GetService(ctx context.Context, cfg config.Config, standalone bool) (engine.Service, func(), error) {
	if standalone {
		st, err := BuildLocalStack(ctx, cfg, r.stackOptions()...)
		if err != nil {
			return nil, nil, err
		}
		return st.Service, st.Close, nil
	}

	c, err := daemon.AttachOrStart(ctx, cfg, r.exePath())
	if err != nil {
		return nil, nil, err
	}
	return c, c.CloseIdleConnections, nil
}

// RunServe starts the shared local daemon (Unix 0600 socket and optional HTTP/MCP TCP listener).
func (r *Runtime) RunServe(ctx context.Context, cfg config.Config, idle time.Duration) error {
	cfg.DaemonIdle = idle
	if err := cfg.Validate(); err != nil {
		return err
	}
	st, err := BuildLocalStack(ctx, cfg, r.stackOptions()...)
	if err != nil {
		return err
	}

	var bgWG sync.WaitGroup
	bgCtx, cancelBG := context.WithCancel(ctx)
	defer func() {
		cancelBG()
		bgWG.Wait()
		st.Close()
	}()

	// Reap expired batch spill directories on startup and hourly (M4).
	pipeline.ReapSpillDir(cfg.SpillDir, cfg.SpillRetention, cfg.SpillMaxBytes)
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-bgCtx.Done():
				return
			case <-ticker.C:
				pipeline.ReapSpillDir(cfg.SpillDir, cfg.SpillRetention, cfg.SpillMaxBytes)
			}
		}
	}()

	// Trigger opt-in background check (strictly a zero-network no-op when update-check is off).
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		checkCtx, cancel := context.WithTimeout(bgCtx, 10*time.Second)
		defer cancel()
		st.Notifier.Check(checkCtx)
	}()

	mcpSrv := mcpserver.NewWithLogger(st.Service, st.Notifier, st.Logger)
	mcpHandler := mcpserver.NewStreamableHTTPHandler(mcpSrv)

	var touchPtr atomic.Pointer[func()]
	onActivity := func() {
		if fn := touchPtr.Load(); fn != nil && *fn != nil {
			(*fn)()
		}
	}
	// A newer binary asks this daemon to exit through POST /v1/daemon/shutdown when it replaces it.
	serveCtx, stopServe := context.WithCancel(ctx)
	defer stopServe()
	handler := httpapi.NewHandler(st.Service, cfg, st.Metrics.Handler(), mcpHandler, onActivity,
		httpapi.WithShutdown(stopServe))

	return daemon.Run(serveCtx, cfg, handler, func(touch func()) {
		touchPtr.Store(&touch)
	})
}

// RunMCP runs the native MCP server over stdio. Unless standalone is requested, the first tool call attaches
// to or starts the shared local daemon; initialize and tools/list never do.
func (r *Runtime) RunMCP(ctx context.Context, cfg config.Config, standalone bool) error {
	logger := newLogger(r.logWriter(), cfg.LogLevel)

	if standalone {
		st, err := BuildLocalStack(ctx, cfg, r.stackOptions()...)
		if err != nil {
			return err
		}
		var bgWG sync.WaitGroup
		bgCtx, cancelBG := context.WithCancel(ctx)
		defer func() {
			cancelBG()
			bgWG.Wait()
			st.Close()
		}()
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			checkCtx, cancel := context.WithTimeout(bgCtx, 10*time.Second)
			defer cancel()
			st.Notifier.Check(checkCtx)
		}()
		mcpSrv := mcpserver.NewWithLogger(st.Service, st.Notifier, logger)
		return mcpserver.RunStdio(ctx, mcpSrv, os.Stdin, os.Stdout)
	}

	// The daemon is attached on the first tool call, not at startup. A client that only lists the tools
	// (a harness probing its servers, or "doctor") starts no daemon, and a failed attach is reported in the
	// tool result and retried by the next call.
	// When the daemon's files cannot be prepared on this machine, the session answers in this process from then on.
	var setupNotice sync.Once
	svc := newLazyService(func(ctx context.Context) (engine.Service, func(), error) {
		attached, cleanup, err := r.GetService(ctx, cfg, false)
		if err == nil || !daemon.IsSetupError(err) {
			return attached, cleanup, err
		}
		setupNotice.Do(func() { _, _ = fmt.Fprintln(r.logWriter(), cli.SetupFallbackNotice(err)) })
		local := cfg
		local.ListenAddr = "off"
		return r.GetService(ctx, local, true)
	}, logger)
	defer svc.Close()

	var bgWG sync.WaitGroup
	bgCtx, cancelBG := context.WithCancel(ctx)
	var closeDoer func()
	defer func() {
		cancelBG()
		bgWG.Wait()
		if closeDoer != nil {
			closeDoer()
		}
	}()

	var notifier engine.UpdateNoticeProvider
	statePath := r.updateStatePath
	if statePath == "" {
		statePath, _ = updatecheck.SettingPath()
	}
	mode, _, _ := updatecheck.ResolveMode(cfg.UpdateCheckEnv, statePath)
	if mode == updatecheck.ModeOn {
		doer, cd, doerErr := r.httpDoerContext(bgCtx, cfg)
		if doerErr == nil {
			closeDoer = cd
			n := updatecheck.NewNotifier(updatecheck.Options{
				StatePath:      statePath,
				EnvValue:       cfg.UpdateCheckEnv,
				CurrentVersion: version.Version,
				HTTP:           doer,
				ExePath:        r.exePath(),
				Repo:           brand.Repo,
				ProductsURL:    brand.ProductsCatalogURL,
				Logger:         logger,
			})
			notifier = n
			bgWG.Add(1)
			go func() {
				defer bgWG.Done()
				checkCtx, cancel := context.WithTimeout(bgCtx, 10*time.Second)
				defer cancel()
				n.Check(checkCtx)
			}()
		}
	}

	mcpSrv := mcpserver.NewWithLogger(svc, notifier, logger)
	return mcpserver.RunStdio(ctx, mcpSrv, os.Stdin, os.Stdout)
}

// EgressStatus probes the configured outbound egress layer and checks for duplicate WireGuard keys.
func (r *Runtime) EgressStatus(ctx context.Context, cfg config.Config) (engine.EgressStatus, error) {
	logger := newLogger(r.logWriter(), cfg.LogLevel)
	eg, err := egress.NewController(ctx, cfg, logger)
	if err != nil {
		return engine.EgressStatus{
			Mode:    string(cfg.Egress),
			Healthy: false,
			Detail:  err.Error(),
		}, err
	}
	defer func() { _ = eg.Close() }()

	st := eg.Status(ctx)
	if cfgDir, dirErr := os.UserConfigDir(); dirErr == nil && cfgDir != "" {
		if dups, dupErr := egress.CheckDuplicateWGKeys(cfgDir); dupErr == nil && len(dups) > 0 {
			st.DuplicateKeyPaths = dups
		}
	}
	return st, nil
}

// DuplicateWGKeys scans sibling Webtile WireGuard configs for reused private keys (M7).
func (r *Runtime) DuplicateWGKeys(configBaseDir string) ([]string, error) {
	return egress.CheckDuplicateWGKeys(configBaseDir)
}

// HTTPDoer constructs a standalone SSRF-safe HTTPDoer for CLI update/check operations.
func (r *Runtime) HTTPDoer(cfg config.Config) (engine.HTTPDoer, func(), error) {
	return r.httpDoerContext(context.Background(), cfg)
}

func (r *Runtime) httpDoerContext(ctx context.Context, cfg config.Config) (engine.HTTPDoer, func(), error) {
	if r.httpDoer != nil {
		return r.httpDoer, func() {
			if c, ok := r.httpDoer.(io.Closer); ok {
				_ = c.Close()
			}
		}, nil
	}
	logger := newLogger(r.logWriter(), cfg.LogLevel)
	eg, err := egress.NewController(ctx, cfg, logger)
	if err != nil {
		return nil, nil, err
	}
	client, err := httpclient.NewContext(ctx, cfg, eg, httpclient.WithVersion(version.Version))
	if err != nil {
		_ = eg.Close()
		return nil, nil, err
	}
	return client, func() {
		client.Close()
		_ = eg.Close()
	}, nil
}

func (r *Runtime) exePath() string {
	if strings.TrimSpace(r.ExePath) != "" {
		return r.ExePath
	}
	exe, _ := os.Executable()
	return exe
}

func (r *Runtime) logWriter() io.Writer {
	if r.LogOut != nil {
		return r.LogOut
	}
	return os.Stderr
}

func newLogger(w io.Writer, level string) *slog.Logger {
	var lvl slog.Level
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: lvl}))
}

// applyGoMemLimit configures the Go runtime soft memory limit if a valid byte-size string is supplied
// and the GOMEMLIMIT environment variable is not already set explicitly by the operator.
func applyGoMemLimit(spec string) {
	if os.Getenv("GOMEMLIMIT") != "" {
		return
	}
	limit, ok := parseMemLimit(spec)
	if !ok || limit <= 0 {
		return
	}
	debug.SetMemoryLimit(limit)
}

func parseMemLimit(spec string) (int64, bool) {
	s := strings.TrimSpace(spec)
	if s == "" {
		return 0, false
	}
	type suffixMult struct {
		suffix string
		mult   int64
	}
	units := []suffixMult{
		{"GiB", 1 << 30},
		{"MiB", 1 << 20},
		{"KiB", 1 << 10},
		{"GB", 1_000_000_000},
		{"MB", 1_000_000},
		{"KB", 1_000},
		{"B", 1},
	}
	for _, u := range units {
		if strings.HasSuffix(s, u.suffix) {
			numStr := strings.TrimSpace(strings.TrimSuffix(s, u.suffix))
			n, err := strconv.ParseInt(numStr, 10, 64)
			if err != nil || n <= 0 {
				return 0, false
			}
			return n * u.mult, true
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// ParseMemLimitForTest exposes mem-limit parsing checks for unit tests.
func ParseMemLimitForTest(spec string) (int64, bool) {
	return parseMemLimit(spec)
}

// SummaryString formats a one-line readiness summary for diagnostics.
func SummaryString(info engine.ReadinessInfo) string {
	return fmt.Sprintf("ready=%t egress=%s tierA=%d tierB=%d tierC=%d",
		info.Ready, info.EgressMode, info.HealthyTierA, info.HealthyTierB, info.HealthyTierC)
}
