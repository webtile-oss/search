package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/daemon"
	"github.com/webtile-oss/search/internal/setup"
)

// harnessDoctorHost returns a doctor host whose machine has a claude binary and a claude configuration that registers
// the server with command. Any attempt to run a program through setup fails the test.
func harnessDoctorHost(t *testing.T, command string, onSetupEnv func()) (doctorHost, string) {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	bin := filepath.Join(root, "bin")
	for _, d := range []string{home, bin} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // G306: a fake tool must be executable.
		t.Fatal(err)
	}
	entry := `{"mcpServers":{"webtile-search":{"command":"` + command + `","args":["mcp"]}}}`
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(entry), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgBase := filepath.Join(root, "cfg")
	host := doctorHost{
		userConfigDir: func() (string, error) { return cfgBase, nil },
		lookPath:      func(string) (string, error) { return "", exec.ErrNotFound },
		setupEnv: func() setup.Env {
			if onSetupEnv != nil {
				onSetupEnv()
			}
			return setup.Env{
				Home:          home,
				Cwd:           root,
				GOOS:          runtime.GOOS,
				Getenv:        func(k string) string { return map[string]string{"PATH": bin}[k] },
				UserConfigDir: func() (string, error) { return cfgBase, nil },
				UserCacheDir:  func() (string, error) { return filepath.Join(root, "cache"), nil },
				LookPath:      func(string) (string, error) { return "", exec.ErrNotFound },
				Executable:    func() (string, error) { return "/usr/local/bin/webtile-search", nil },
				RunCommand: func(_ context.Context, _, bin string, args, _ []string) (setup.CommandResult, error) {
					t.Errorf("doctor ran %s %v", bin, args)
					return setup.CommandResult{}, nil
				},
			}
		},
		loadConfig: func() (config.Config, error) { return config.Default(), nil },
	}
	return host, home
}

// TestDoctorSkipMCPStartsNothingAndReadsHarnessesFromFiles checks that doctor --skip-mcp neither starts the MCP server
// nor runs any agent tool: it inspects the daemon first, read-only, and then reads the harness configuration from files.
func TestDoctorSkipMCPStartsNothingAndReadsHarnessesFromFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake claude is a shell script")
	}
	rt := &fakeDaemonRuntime{status: daemon.Status{Running: false, Compatible: true, Endpoint: "/run/d.sock"}}
	statusAsked := false
	rtWrapped := &orderedDaemonRuntime{fakeDaemonRuntime: rt, onStatus: func() { statusAsked = true }}
	host, _ := harnessDoctorHost(t, "/nonexistent/webtile-search", func() {
		if !statusAsked {
			t.Error("the harness configuration was read before the daemon was inspected")
		}
	})

	var out, errOut bytes.Buffer
	code := executeDoctor(t.Context(), []string{"--skip-mcp", "--json"}, host, &out, &errOut, rtWrapped)
	if rt.mcpCalls != 0 {
		t.Fatalf("--skip-mcp started the MCP server %d times", rt.mcpCalls)
	}
	if code != ExitFailure {
		t.Fatalf("doctor with a registered command that does not exist = %d, want %d\n%s", code, ExitFailure, out.String())
	}
	var rep doctorReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("doctor --json output: %v\n%s", err, out.String())
	}
	if rep.MCP.Skipped != "--skip-mcp" || rep.MCP.Checked || rep.Daemon.Running {
		t.Fatalf("mcp = %+v, daemon = %+v; want a skipped MCP check and a daemon that is not running", rep.MCP, rep.Daemon)
	}
	if rep.Scan == nil || rep.Scan.Harness("claude") == nil || !rep.Scan.Harness("claude").Installed {
		t.Fatalf("the JSON report has no scan with claude: %+v", rep.Scan)
	}
	var claude *setup.HarnessStatus
	for i := range rep.Harnesses {
		if rep.Harnesses[i].Name == "claude" {
			claude = &rep.Harnesses[i]
		}
	}
	if claude == nil || !claude.Broken || claude.Connected {
		t.Fatalf("claude status = %+v, want broken", claude)
	}

	out.Reset()
	if code := executeDoctor(t.Context(), []string{"--skip-mcp"}, host, &out, &errOut, rtWrapped); code != ExitFailure {
		t.Fatalf("text doctor = %d", code)
	}
	for _, want := range []string{
		"SKIP mcp: --skip-mcp",
		"FAIL harness/claude: registered in",
		"FAIL harness/claude: the command of webtile-search in",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("doctor output lacks %q:\n%s", want, out.String())
		}
	}
}

type orderedDaemonRuntime struct {
	*fakeDaemonRuntime
	onStatus func()
}

func (o *orderedDaemonRuntime) DaemonStatus(ctx context.Context, cfg config.Config) (daemon.Status, error) {
	o.onStatus()
	return o.fakeDaemonRuntime.DaemonStatus(ctx, cfg)
}

func TestDoctorHarnessWithAWorkingEntryIsHealthy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake claude is a shell script")
	}
	exe := filepath.Join(t.TempDir(), "webtile-search")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // G306: the fake binary must be executable.
		t.Fatal(err)
	}
	host, _ := harnessDoctorHost(t, exe, nil)
	var out, errOut bytes.Buffer
	rt := &fakeDaemonRuntime{status: daemon.Status{Compatible: true, Endpoint: "/run/d.sock"}}
	if code := executeDoctor(t.Context(), []string{"--skip-mcp"}, host, &out, &errOut, rt); code != ExitOK {
		t.Fatalf("doctor = %d\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "OK harness/claude: connected") {
		t.Fatalf("doctor output:\n%s", out.String())
	}
}
