package cli

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/daemon"
	"github.com/webtile-oss/search/internal/setup"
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
