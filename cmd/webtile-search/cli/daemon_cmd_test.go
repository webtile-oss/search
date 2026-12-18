package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/daemon"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/setup"
	"github.com/webtile-oss/search/internal/version"
)

// fakeDaemonRuntime adds DaemonController to fakeRuntime.
type fakeDaemonRuntime struct {
	fakeRuntime
	status    daemon.Status
	statusErr error
	stop      daemon.StopResult
	stopErr   error
	mcpTools  int
	mcpErr    error
	mcpCalls  int
	// afterMCP replaces status once CheckMCP ran, as starting "mcp" replaces an outdated daemon.
	afterMCP *daemon.Status
}

func (f *fakeDaemonRuntime) DaemonStatus(context.Context, config.Config) (daemon.Status, error) {
	return f.status, f.statusErr
}

func (f *fakeDaemonRuntime) DaemonStop(context.Context, config.Config) (daemon.StopResult, error) {
	return f.stop, f.stopErr
}

func (f *fakeDaemonRuntime) CheckMCP(context.Context) (int, error) {
	f.mcpCalls++
	if f.afterMCP != nil && f.mcpErr == nil {
		f.status = *f.afterMCP
	}
	return f.mcpTools, f.mcpErr
}

func TestVersionFlag(t *testing.T) {
	t.Parallel()
	for _, arg := range []string{"--version", "-version", "-v"} {
		var out, errOut bytes.Buffer
		if code := Run(t.Context(), []string{arg}, nil, &out, &errOut, &fakeRuntime{}); code != ExitOK {
			t.Fatalf("%s = %d: %s", arg, code, errOut.String())
		}
		if !strings.HasPrefix(out.String(), "webtile-search ") {
			t.Fatalf("%s printed %q", arg, out.String())
		}
	}
}

func TestDaemonCommand(t *testing.T) {
	t.Parallel()
	rt := &fakeDaemonRuntime{
		status: daemon.Status{Running: true, Version: "0c45896", Endpoint: "/run/d.sock", Problem: "daemon egressMode \"wireguard\" does not match expected \"direct\""},
		stop:   daemon.StopResult{Running: true, Version: "0c45896", Method: "signal", PID: 42},
	}
	var out, errOut bytes.Buffer
	if code := Run(t.Context(), []string{"daemon", "status"}, nil, &out, &errOut, rt); code != ExitFailure {
		t.Fatalf("daemon status of an incompatible daemon = %d, want %d", code, ExitFailure)
	}
	if !strings.Contains(out.String(), "not usable by this binary") || !strings.Contains(out.String(), "0c45896") {
		t.Fatalf("daemon status output = %q", out.String())
	}

	out.Reset()
	if code := Run(t.Context(), []string{"daemon", "stop"}, nil, &out, &errOut, rt); code != ExitOK {
		t.Fatalf("daemon stop = %d: %s", code, errOut.String())
	}
	if got := out.String(); got != "daemon: stopped version 0c45896 (signal, pid 42)\n" {
		t.Fatalf("daemon stop output = %q", got)
	}

	out.Reset()
	if code := Run(t.Context(), []string{"daemon", "stop", "--json"}, nil, &out, &errOut, rt); code != ExitOK || !strings.Contains(out.String(), `"method": "signal"`) {
		t.Fatalf("daemon stop --json = %d %q", code, out.String())
	}

	rt.stopErr = errors.New("boom")
	errOut.Reset()
	if code := Run(t.Context(), []string{"daemon", "stop"}, nil, &out, &errOut, rt); code == ExitOK || !strings.Contains(errOut.String(), "boom") {
		t.Fatalf("daemon stop failure = %d %q", code, errOut.String())
	}
	if code := Run(t.Context(), []string{"daemon"}, nil, &out, &errOut, rt); code != ExitUsage {
		t.Fatalf("daemon without subcommand = %d, want usage", code)
	}
	if code := Run(t.Context(), []string{"daemon", "status"}, nil, &out, &errOut, &fakeRuntime{}); code != ExitFailure {
		t.Fatalf("daemon status without a controller = %d, want failure", code)
	}
}

func daemonDoctorHost(t *testing.T) doctorHost {
	t.Helper()
	root := t.TempDir()
	cfgBase := filepath.Join(root, "cfg")
	return doctorHost{
		userConfigDir: func() (string, error) { return cfgBase, nil },
		lookPath:      func(string) (string, error) { return "", exec.ErrNotFound },
		setupEnv: func() setup.Env {
			return setup.Env{
				Home:          filepath.Join(root, "home"),
				UserConfigDir: func() (string, error) { return cfgBase, nil },
				UserCacheDir:  func() (string, error) { return filepath.Join(root, "cache"), nil },
				LookPath:      func(string) (string, error) { return "", exec.ErrNotFound },
				Executable:    func() (string, error) { return "/usr/local/bin/webtile-search", nil },
			}
		},
		loadConfig: func() (config.Config, error) { return config.Default(), nil },
	}
}

func TestDoctorReportsStaleDaemonAndMCPFailure(t *testing.T) {
	t.Parallel()
	rt := &fakeDaemonRuntime{
		status: daemon.Status{Running: true, Compatible: true, Version: "0c45896", Endpoint: "/run/d.sock", Action: daemon.ActionReplace,
			Warning: `the running daemon (version "0c45896") is older than this binary (version "0.1.0"); the next start replaces it`},
		mcpErr: errors.New("the engines tool returned an error: DAEMON_UNAVAILABLE"),
	}
	var out, errOut bytes.Buffer
	if code := executeDoctor(t.Context(), nil, daemonDoctorHost(t), &out, &errOut, rt); code != ExitFailure {
		t.Fatalf("doctor with a stale daemon = %d, want failure\n%s", code, out.String())
	}
	for _, want := range []string{
		`FAIL daemon: the running daemon (version "0c45896") is older than this binary (version "0.1.0"); the next start replaces it (/run/d.sock)`,
		`FAIL mcp: "webtile-search mcp" did not serve tools: the engines tool returned an error`,
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("doctor output is missing %q:\n%s", want, out.String())
		}
	}
}

func TestDoctorDaemonHealthyAndSkipMCP(t *testing.T) {
	t.Parallel()
	rt := &fakeDaemonRuntime{
		status:   daemon.Status{Running: true, Compatible: true, Version: "0.1.0", Endpoint: "/run/d.sock"},
		mcpTools: 4,
	}
	var out, errOut bytes.Buffer
	if code := executeDoctor(t.Context(), nil, daemonDoctorHost(t), &out, &errOut, rt); code != ExitOK {
		t.Fatalf("doctor = %d\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "OK daemon: running version 0.1.0") || !strings.Contains(out.String(), `OK mcp: "webtile-search mcp" started and served 4 tools`) {
		t.Fatalf("doctor output:\n%s", out.String())
	}

	out.Reset()
	if code := executeDoctor(t.Context(), []string{"--skip-mcp"}, daemonDoctorHost(t), &out, &errOut, rt); code != ExitOK {
		t.Fatalf("doctor --skip-mcp = %d\n%s", code, out.String())
	}
	if rt.mcpCalls != 1 || !strings.Contains(out.String(), "SKIP mcp: --skip-mcp") {
		t.Fatalf("--skip-mcp still ran the MCP check (calls=%d):\n%s", rt.mcpCalls, out.String())
	}
}

func TestDoctorReportsDaemonReplacedByMCPCheck(t *testing.T) {
	t.Parallel()
	rt := &fakeDaemonRuntime{
		status:   daemon.Status{Running: true, Compatible: true, Version: "0c45896", Endpoint: "/run/d.sock", Action: daemon.ActionReplace, Warning: "outdated"},
		afterMCP: &daemon.Status{Running: true, Compatible: true, Version: "0.1.1", Endpoint: "/run/d.sock"},
		mcpTools: 4,
	}
	var out, errOut bytes.Buffer
	if code := executeDoctor(t.Context(), nil, daemonDoctorHost(t), &out, &errOut, rt); code != ExitOK {
		t.Fatalf("doctor = %d, want OK once the MCP check replaced the daemon\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "OK daemon: replaced outdated version 0c45896; now running version 0.1.1 at /run/d.sock") {
		t.Fatalf("doctor output:\n%s", out.String())
	}
}

func TestDoctorWarnsAboutKeptDaemon(t *testing.T) {
	t.Parallel()
	rt := &fakeDaemonRuntime{
		status: daemon.Status{Running: true, Compatible: true, Version: "0.1.0", Endpoint: "/run/d.sock", Action: daemon.ActionKeepExplicit,
			Warning: "the running daemon is older and was started explicitly"},
		mcpTools: 4,
	}
	var out, errOut bytes.Buffer
	if code := executeDoctor(t.Context(), nil, daemonDoctorHost(t), &out, &errOut, rt); code != ExitOK {
		t.Fatalf("a kept daemon is a warning, not a failure: doctor = %d\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "WARN daemon: the running daemon is older and was started explicitly (/run/d.sock)") {
		t.Fatalf("doctor output:\n%s", out.String())
	}
}

type fakeDaemonWithEnginesRuntime struct {
	fakeDaemonRuntime
	enginesRes   engine.EnginesResult
	enginesErr   error
	enginesCalls int
}

func (f *fakeDaemonWithEnginesRuntime) DaemonEngines(context.Context, config.Config) (engine.EnginesResult, error) {
	f.enginesCalls++
	return f.enginesRes, f.enginesErr
}

func TestDoctorSurfacesActiveCooldownsAndDDGHintWithoutSpawningDaemon(t *testing.T) {
	t.Parallel()

	// 1. Running compatible daemon with active DDG cooldown surfaces cooldowns + SearXNG init hint.
	rtRunning := &fakeDaemonWithEnginesRuntime{
		fakeDaemonRuntime: fakeDaemonRuntime{
			status: daemon.Status{Running: true, Compatible: true, Version: "0.1.2", Endpoint: "/run/d.sock"},
		},
		enginesRes: engine.EnginesResult{
			Engines: []engine.Info{
				{ID: "ddg", Tier: engine.TierB, Enabled: true, CircuitState: "open", CooldownRemainingMs: 175_000},
				{ID: "gdelt", Tier: engine.TierA, Enabled: false, CircuitState: "open", CooldownRemainingMs: 300_000},
				{ID: "hn", Tier: engine.TierA, Enabled: true, CircuitState: "closed"},
			},
		},
	}

	var out, errOut bytes.Buffer
	if code := executeDoctor(t.Context(), []string{"--skip-mcp"}, daemonDoctorHost(t), &out, &errOut, rtRunning); code != ExitOK {
		t.Fatalf("doctor text = %d: %s\n%s", code, errOut.String(), out.String())
	}
	if !strings.Contains(out.String(), "WARN cooldowns: ddg=open(2m55s), gdelt=open(5m0s)") {
		t.Fatalf("doctor text missing active cooldown line:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "webtile-search searxng init") || !strings.Contains(out.String(), "WEBTILE_SEARCH_SEARXNG_URL") {
		t.Fatalf("doctor text missing actionable DDG -> SearXNG hint:\n%s", out.String())
	}

	out.Reset()
	if code := executeDoctor(t.Context(), []string{"--skip-mcp", "--json"}, daemonDoctorHost(t), &out, &errOut, rtRunning); code != ExitOK {
		t.Fatalf("doctor json = %d: %s", code, errOut.String())
	}
	var rep doctorReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal doctor json: %v", err)
	}
	if len(rep.EngineCooldowns) != 2 || rep.EngineCooldowns[0].Engine != "ddg" || rep.EngineCooldowns[0].CooldownRemainingMs != 175_000 {
		t.Fatalf("unexpected EngineCooldowns: %+v", rep.EngineCooldowns)
	}
	if len(rep.Hints) == 0 || !strings.Contains(rep.Hints[0], "DuckDuckGo is in cooldown") {
		t.Fatalf("expected DDG cooldown hint first in JSON hints, got %+v", rep.Hints)
	}

	// 2. When daemon is NOT running, doctor --skip-mcp must NEVER call DaemonEngines or start a daemon.
	rtStopped := &fakeDaemonWithEnginesRuntime{
		fakeDaemonRuntime: fakeDaemonRuntime{
			status: daemon.Status{Running: false, Compatible: false, Endpoint: "/run/d.sock"},
		},
	}
	out.Reset()
	if code := executeDoctor(t.Context(), []string{"--skip-mcp", "--json"}, daemonDoctorHost(t), &out, &errOut, rtStopped); code != ExitOK {
		t.Fatalf("doctor stopped = %d: %s", code, errOut.String())
	}
	if rtStopped.enginesCalls != 0 {
		t.Fatalf("DaemonEngines called %d times when daemon not running, want 0", rtStopped.enginesCalls)
	}
}

// TestEnginesAnswersInThisProcessWhenTheDaemonCannotBeSetUp checks the fallback for a daemon directory that cannot be
// prepared: the static engine list needs no daemon, so the command answers in this process and names the cause on stderr.
func TestEnginesAnswersInThisProcessWhenTheDaemonCannotBeSetUp(t *testing.T) {
	t.Parallel()
	setupErr := daemon.SetupError(errors.New("daemon: create directory /ro/run: read-only file system"))
	rt := &fakeRuntime{getServiceFn: func(_ context.Context, _ config.Config, standalone bool) (engine.Service, func(), error) {
		if !standalone {
			return nil, nil, setupErr
		}
		return &fakeService{enginesFn: func(context.Context, engine.Vertical) (engine.EnginesResult, error) {
			return engine.EnginesResult{Version: "v-fallback"}, nil
		}}, func() {}, nil
	}}

	var out, errOut bytes.Buffer
	code := Run(context.Background(), []string{"engines", "--json"}, nil, &out, &errOut, rt)
	if code != ExitOK {
		t.Fatalf("engines = %d, want 0; stderr=%s", code, errOut.String())
	}
	if !rt.lastStandalone {
		t.Error("the fallback did not answer in this process")
	}
	if !strings.Contains(out.String(), `"version": "v-fallback"`) {
		t.Errorf("stdout does not carry the fallback engine list: %s", out.String())
	}
	if !strings.Contains(errOut.String(), "read-only file system") || !strings.Contains(errOut.String(), "XDG_RUNTIME_DIR/XDG_CACHE_HOME") {
		t.Errorf("stderr does not name the cause and the fix: %s", errOut.String())
	}
}

// TestEnginesDoesNotAnswerInProcessForOtherDaemonErrors checks that only a setup failure falls back: a daemon that is
// unreachable or incompatible still fails the command.
func TestEnginesDoesNotAnswerInProcessForOtherDaemonErrors(t *testing.T) {
	t.Parallel()
	rt := &fakeRuntime{getServiceFn: func(context.Context, config.Config, bool) (engine.Service, func(), error) {
		return nil, nil, errors.New("daemon: running version 0.1.1 is not usable")
	}}

	var out, errOut bytes.Buffer
	code := Run(context.Background(), []string{"engines"}, nil, &out, &errOut, rt)
	if code != ExitFailure {
		t.Fatalf("engines = %d, want 1", code)
	}
	if rt.lastStandalone {
		t.Error("an incompatible daemon fell back to this process")
	}
	if strings.Contains(errOut.String(), "answering in this process") {
		t.Errorf("a daemon error printed the setup notice: %s", errOut.String())
	}
}

// TestVersionLineFormat checks the version line of the shared format, with the build date that is set and with the
// "unknown" value that an unstamped build keeps.
func TestVersionLineFormat(t *testing.T) {
	t.Parallel()
	stamped := version.Info{Version: "v0.1.4", Commit: "abc1234", Date: "2026-12-18T12:00:00Z", GoVersion: "go1.27.5", Platform: "linux/amd64"}
	if got, want := versionLine(stamped), "webtile-search v0.1.4 (commit abc1234, built 2026-12-18T12:00:00Z, go1.27.5, linux/amd64)"; got != want {
		t.Errorf("versionLine() = %q, want %q", got, want)
	}
	unstamped := version.Info{Version: "dev", Commit: "unknown", Date: "unknown", GoVersion: "go1.27.5", Platform: "windows/amd64"}
	if got, want := versionLine(unstamped), "webtile-search dev (commit unknown, built unknown, go1.27.5, windows/amd64)"; got != want {
		t.Errorf("versionLine() = %q, want %q", got, want)
	}
}
