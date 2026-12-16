package daemon

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/webtile-oss/search/internal/brand"
	"github.com/webtile-oss/search/internal/client"
	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
	"github.com/webtile-oss/search/internal/update"
	"github.com/webtile-oss/search/internal/version"
)

// Timeouts for stopping a daemon. stopGraceTimeout covers the daemon's own 10 second drain plus margin.
var (
	stopGraceTimeout = defaultDrainTimeout + 5*time.Second
	stopKillTimeout  = 3 * time.Second
	stopPollInterval = 25 * time.Millisecond
	// replaceWaitTimeout bounds how long a process that lost the start lock waits for another process
	// to stop an outdated daemon and start a compatible one.
	replaceWaitTimeout = stopGraceTimeout + stopKillTimeout + attachWaitTimeout
)

// VersionAction classifies a running daemon's version against this binary's.
type VersionAction int

const (
	// VersionMatch means the daemon runs the same version as this binary.
	VersionMatch VersionAction = iota
	// VersionTolerate means this binary is a development build, so it accepts whatever runs.
	VersionTolerate
	// VersionOutdated means the daemon runs an older release or an unreleased build.
	VersionOutdated
	// VersionNewerDaemon means the daemon runs a newer release than this binary.
	VersionNewerDaemon
)

// ClassifyVersion compares a daemon reporting daemonVersion with a binary at binaryVersion. Only a release
// binary (MAJOR.MINOR.PATCH) ever considers a daemon outdated.
func ClassifyVersion(daemonVersion, binaryVersion string) VersionAction {
	d := strings.TrimPrefix(strings.TrimSpace(daemonVersion), "v")
	b := strings.TrimPrefix(strings.TrimSpace(binaryVersion), "v")
	switch {
	case d == b:
		return VersionMatch
	case !update.IsReleaseVersion(b):
		return VersionTolerate
	}
	if cmp, ok := update.CompareVersions(d, b); ok && cmp > 0 {
		return VersionNewerDaemon
	}
	return VersionOutdated
}

// Action is what a client does with a running daemon whose security settings it accepts.
type Action string

const (
	// ActionAttach uses the daemon: same version, or this binary is a development build.
	ActionAttach Action = "attach"
	// ActionReplace stops an outdated auto-started daemon and starts this binary's version.
	ActionReplace Action = "replace"
	// ActionKeepExplicit uses an outdated daemon that was started explicitly (serve by hand or a
	// service manager); a client never stops it.
	ActionKeepExplicit Action = "keep-explicit"
	// ActionKeepNewer uses a daemon that runs a newer release than this binary.
	ActionKeepNewer Action = "keep-newer"
)

// Decision is the outcome of Decide.
type Decision struct {
	Action        Action
	DaemonVersion string
	BinaryVersion string
	AutoStarted   bool
}

// Decide chooses what a binary at binaryVersion does with the daemon described by info. A daemon counts as
// auto-started when it says so, or, for earlier builds that do not report it, when its
// command line (read through the Unix socket peer credentials) is the one clients spawn.
func Decide(cfg config.Config, info engine.ReadinessInfo, binaryVersion string) Decision {
	d := Decision{Action: ActionAttach, DaemonVersion: info.Version, BinaryVersion: binaryVersion}
	switch ClassifyVersion(info.Version, binaryVersion) {
	case VersionOutdated:
		d.AutoStarted = info.AutoStarted || peerAutoStarted(cfg)
		if d.AutoStarted {
			d.Action = ActionReplace
		} else {
			d.Action = ActionKeepExplicit
		}
	case VersionNewerDaemon:
		d.Action = ActionKeepNewer
	}
	return d
}

// Warning explains a version difference, or returns "" when there is none worth reporting.
func (d Decision) Warning() string {
	switch d.Action {
	case ActionReplace:
		return fmt.Sprintf("the running daemon (version %q) is older than this binary (version %q); the next start replaces it", d.DaemonVersion, d.BinaryVersion)
	case ActionKeepExplicit:
		return fmt.Sprintf("the running daemon (version %q) is older than this binary (version %q) and was started explicitly, so it is left running; restart it, or run %q", d.DaemonVersion, d.BinaryVersion, brand.BinaryName+" daemon stop")
	case ActionKeepNewer:
		return fmt.Sprintf("the running daemon (version %q) is newer than this binary (version %q); update this binary", d.DaemonVersion, d.BinaryVersion)
	default:
		return ""
	}
}

func (d Decision) log() {
	if w := d.Warning(); w != "" {
		slog.Default().Warn(w)
	}
}

// peerAutoStarted reports whether the process listening on the Unix socket was started by a client.
func peerAutoStarted(cfg config.Config) bool {
	if !supportsUnixSockets || cfg.SocketPath == "" {
		return false
	}
	pid, uid, err := socketPeer(cfg.SocketPath)
	if err != nil || uid != os.Getuid() || pid <= 0 {
		return false
	}
	args, err := processArgs(pid)
	if err != nil {
		return false
	}
	return isAutoStartedArgs(args)
}

// isAutoStartedArgs reports whether args (argv including argv[0]) is a client-spawned daemon: it carries
// --auto-started, or it is the "serve --listen off --socket" command line that earlier builds spawned.
func isAutoStartedArgs(args []string) bool {
	if len(args) < 2 || args[1] != "serve" {
		return false
	}
	for _, a := range args[2:] {
		if a == "--auto-started" || a == "--auto-started=true" {
			return true
		}
	}
	return len(args) >= 5 && args[2] == "--listen" && args[3] == "off" && args[4] == "--socket"
}

// StopResult describes what StopDaemon did.
type StopResult struct {
	// Running reports whether a daemon answered before the stop.
	Running bool `json:"running"`
	// Version is the version the daemon reported, when it answered.
	Version string `json:"version,omitempty"`
	// Method is "request" when the daemon accepted a shutdown request, "signal" when it was sent
	// SIGTERM, or "kill" when it had to be killed.
	Method string `json:"method,omitempty"`
	// PID is the daemon process id, when it was known.
	PID int `json:"pid,omitempty"`
}

// Status describes the daemon that cfg points at, without starting one.
type Status struct {
	Running bool   `json:"running"`
	Version string `json:"version,omitempty"`
	// Compatible reports whether the daemon's security settings match this binary's configuration.
	Compatible bool `json:"compatible"`
	// AutoStarted reports a daemon that a client started on demand.
	AutoStarted bool `json:"autoStarted,omitempty"`
	// Action is what this binary does with the running daemon (see Action).
	Action Action `json:"action,omitempty"`
	// Problem explains why the daemon is not compatible.
	Problem string `json:"problem,omitempty"`
	// Warning explains a version difference.
	Warning string `json:"warning,omitempty"`
	// Endpoint is the socket path or base URL that was probed.
	Endpoint string `json:"endpoint"`
}

// Inspect probes the daemon for cfg and reports its version and compatibility. It never starts,
// stops or replaces a daemon.
func Inspect(ctx context.Context, cfg config.Config, binaryVersion string) (Status, error) {
	c, _, _, err := resolveClientAndSpawn(cfg)
	if err != nil {
		return Status{}, err
	}
	defer c.CloseIdleConnections()
	st := Status{Endpoint: endpointName(cfg)}
	if supportsUnixSockets && cfg.SocketPath != "" {
		if vErr := client.VerifyUnixSocket(cfg.SocketPath); vErr != nil {
			if errors.Is(vErr, fs.ErrNotExist) {
				return st, nil
			}
			return st, vErr
		}
	}
	info, probeErr := probeClient(ctx, c)
	if probeErr != nil {
		if client.IsUnreachable(probeErr) {
			return st, nil
		}
		return st, probeErr
	}
	st.Running = true
	st.Version = info.Version
	if compatErr := CheckCompatibility(cfg, info); compatErr != nil {
		st.Problem = messageOf(compatErr)
		return st, nil
	}
	st.Compatible = true
	d := Decide(cfg, info, binaryVersion)
	st.Action = d.Action
	st.AutoStarted = d.AutoStarted
	st.Warning = d.Warning()
	return st, nil
}

// InspectEngines queries GET /v1/engines on an already-running compatible daemon.
// It never starts, stops, or replaces a daemon.
func InspectEngines(ctx context.Context, cfg config.Config) (engine.EnginesResult, error) {
	c, _, _, err := resolveClientAndSpawn(cfg)
	if err != nil {
		return engine.EnginesResult{}, err
	}
	defer c.CloseIdleConnections()
	if supportsUnixSockets && cfg.SocketPath != "" {
		if vErr := client.VerifyUnixSocket(cfg.SocketPath); vErr != nil {
			return engine.EnginesResult{}, vErr
		}
	}
	info, probeErr := probeClient(ctx, c)
	if probeErr != nil {
		return engine.EnginesResult{}, probeErr
	}
	if compatErr := CheckCompatibility(cfg, info); compatErr != nil {
		return engine.EnginesResult{}, compatErr
	}
	engCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return c.Engines(engCtx, "")
}

// StopDaemon stops the daemon for cfg and waits until its process has exited. It first sends an
// authenticated shutdown request; a daemon without that route (an earlier build) is sent SIGTERM
// through the Unix socket peer credentials, and SIGKILL when it does not exit in time.
func StopDaemon(ctx context.Context, cfg config.Config) (StopResult, error) {
	c, _, _, err := resolveClientAndSpawn(cfg)
	if err != nil {
		return StopResult{}, err
	}
	defer c.CloseIdleConnections()
	if supportsUnixSockets && cfg.SocketPath != "" {
		if vErr := client.VerifyUnixSocket(cfg.SocketPath); vErr != nil {
			if errors.Is(vErr, fs.ErrNotExist) {
				return StopResult{}, nil
			}
			return StopResult{}, vErr
		}
	}
	info, probeErr := probeClient(ctx, c)
	if probeErr != nil {
		if client.IsUnreachable(probeErr) {
			return StopResult{}, nil
		}
		return StopResult{}, probeErr
	}
	res := StopResult{Running: true, Version: info.Version}
	return stopRunning(ctx, cfg, c, res)
}

func stopRunning(ctx context.Context, cfg config.Config, c *client.Client, res StopResult) (StopResult, error) {
	pid := 0
	if supportsUnixSockets && cfg.SocketPath != "" {
		if p, uid, perr := socketPeer(cfg.SocketPath); perr == nil && uid == os.Getuid() && p > 0 && p != os.Getpid() {
			pid = p
			res.PID = p
		}
	}

	reqErr := c.Shutdown(ctx)
	switch {
	case reqErr == nil:
		res.Method = "request"
	case pid > 0:
		if err := terminateProcess(pid); err != nil {
			return res, fmt.Errorf("daemon: send SIGTERM to pid %d: %w", pid, err)
		}
		res.Method = "signal"
	default:
		return res, fmt.Errorf("daemon: shutdown request refused (%s) and the daemon process id is unknown on this platform; stop the %s process by hand", messageOf(reqErr), brand.BinaryName)
	}

	if waitGone(ctx, cfg, c, stopGraceTimeout) {
		return res, nil
	}
	if pid <= 0 {
		return res, fmt.Errorf("daemon: still running %s after the shutdown request", stopGraceTimeout)
	}
	if err := killProcess(pid); err != nil {
		return res, fmt.Errorf("daemon: kill pid %d: %w", pid, err)
	}
	res.Method = "kill"
	if waitGone(ctx, cfg, c, stopKillTimeout) {
		return res, nil
	}
	return res, fmt.Errorf("daemon: pid %d still running after SIGKILL", pid)
}

// waitGone polls until the daemon process has exited. With a Unix socket that means its socket lock is
// free, because a daemon holds the lock until it has removed its socket; a closed listener alone is not
// enough, since the old process could otherwise delete the successor's socket. Over TCP it means the
// listener no longer answers.
func waitGone(ctx context.Context, cfg config.Config, c *client.Client, limit time.Duration) bool {
	deadline := time.Now().Add(limit)
	for {
		if gone(ctx, cfg, c) {
			return true
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return false
		}
		t := time.NewTimer(stopPollInterval)
		select {
		case <-ctx.Done():
			t.Stop()
			return false
		case <-t.C:
		}
	}
}

func gone(ctx context.Context, cfg config.Config, c *client.Client) bool {
	if supportsUnixSockets && cfg.SocketPath != "" {
		release, err := AcquireLock(cfg.SocketPath + ".lock")
		if err != nil {
			return false
		}
		_ = release()
		return true
	}
	_, err := probeClient(ctx, c)
	return err != nil && client.IsUnreachable(err)
}

// waitForCompatible waits while another process holds the start lock, which may be stopping an outdated
// daemon. It returns once a compatible daemon answers, or with the last error when limit passes.
func waitForCompatible(ctx context.Context, c *client.Client, cfg config.Config, limit time.Duration) error {
	deadline := time.NewTimer(limit)
	defer deadline.Stop()
	backoff := 20 * time.Millisecond
	const maxBackoff = 200 * time.Millisecond
	var lastErr error
	for {
		info, err := probeClient(ctx, c)
		switch {
		case err == nil:
			if compatErr := CheckCompatibility(cfg, info); compatErr != nil {
				return compatErr
			}
			d := Decide(cfg, info, version.Version)
			if d.Action != ActionReplace {
				d.log()
				return nil
			}
			lastErr = serr.New(serr.CodeDaemonUnavailable, "timed out waiting for another process to replace the daemon: "+d.Warning())
		case !client.IsUnreachable(err):
			return err
		default:
			lastErr = serr.Wrap(serr.CodeDaemonUnavailable, "timed out waiting for daemon readiness", err)
		}
		wait := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			wait.Stop()
			return fmt.Errorf("daemon: wait canceled: %w", ctx.Err())
		case <-deadline.C:
			wait.Stop()
			return lastErr
		case <-wait.C:
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

func endpointName(cfg config.Config) string {
	if supportsUnixSockets && cfg.SocketPath != "" {
		return cfg.SocketPath
	}
	listen := cfg.ListenAddr
	if listen == "" || isListenOff(listen) {
		listen = brand.DefaultListenAddr
	}
	return "http://" + listen
}

// messageOf returns the human message of err without the error code prefix.
func messageOf(err error) string {
	var se *serr.Error
	if errors.As(err, &se) && se.Message != "" {
		return se.Message
	}
	if err == nil {
		return ""
	}
	return err.Error()
}

// replaceFailure explains an outdated daemon that could not be stopped.
func replaceFailure(d Decision, stopErr error) error {
	msg := fmt.Sprintf("daemon version %q does not match binary version %q and the old daemon could not be stopped (%s); run %q and retry",
		d.DaemonVersion, d.BinaryVersion, messageOf(stopErr), brand.BinaryName+" daemon stop")
	return serr.Wrap(serr.CodeDaemonUnavailable, msg, stopErr)
}

// infoVersion is a tiny helper so log lines stay short.
func infoVersion(info engine.ReadinessInfo) string {
	if info.Version == "" {
		return "unknown"
	}
	return info.Version
}
