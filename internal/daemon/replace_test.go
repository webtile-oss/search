//go:build linux || darwin

package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/webtile-oss/search/internal/client"
	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/version"
)

func TestClassifyVersion(t *testing.T) {
	t.Parallel()
	cases := []struct {
		daemon, binary string
		want           VersionAction
	}{
		{"0.1.0", "0.1.0", VersionMatch},
		{"v0.1.0", "0.1.0", VersionMatch},
		{"0c45896", "0.1.0", VersionOutdated}, // pre-release build left running by an update
		{"dev", "0.1.0", VersionOutdated},
		{"", "0.1.0", VersionOutdated},
		{"0.1.0", "0.1.1", VersionOutdated},
		{"0.2.0", "0.1.1", VersionNewerDaemon},
		{"0.1.0", "dev", VersionTolerate},
		{"0.1.0", "8da91a4", VersionTolerate},
	}
	for _, tc := range cases {
		if got := ClassifyVersion(tc.daemon, tc.binary); got != tc.want {
			t.Errorf("ClassifyVersion(%q, %q) = %v, want %v", tc.daemon, tc.binary, got, tc.want)
		}
	}
}

// startHelperDaemon starts the test binary as a daemon that reports reportedVersion and returns the
// running command. withShutdown=false simulates an earlier build without the shutdown route.
func startHelperDaemon(t *testing.T, cfg config.Config, reportedVersion string, withShutdown bool) *helperDaemon {
	t.Helper()
	// The auto-start command line of earlier builds, without --auto-started.
	return startHelperDaemonArgs(t, cfg, reportedVersion, withShutdown, "serve", "--listen", "off", "--socket", cfg.SocketPath, "--daemon-idle", "1m")
}

func startHelperDaemonArgs(t *testing.T, cfg config.Config, reportedVersion string, withShutdown bool, args ...string) *helperDaemon {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe, args...) //nolint:gosec // G204: test binary.
	cmd.Env = append(scrubbedDaemonEnv(cfg), "GO_DAEMON_TEST_HELPER=1", "GO_DAEMON_TEST_VERSION="+reportedVersion)
	if !withShutdown {
		cmd.Env = append(cmd.Env, "GO_DAEMON_TEST_NO_SHUTDOWN=1")
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper daemon: %v", err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-exited
	})
	c, err := client.NewUnix(cfg.SocketPath, cfg.AuthToken)
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	defer c.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	info, err := waitForReady(ctx, c, 5*time.Second)
	if err != nil {
		t.Fatalf("helper daemon not ready: %v", err)
	}
	if info.Version != reportedVersion {
		t.Fatalf("helper daemon reports %q, want %q", info.Version, reportedVersion)
	}
	return &helperDaemon{pid: cmd.Process.Pid, exited: exited}
}

// helperDaemon is a daemon process started by a test. exited closes once the process has been reaped.
type helperDaemon struct {
	pid    int
	exited chan struct{}
}

func (h *helperDaemon) hasExited(wait time.Duration) bool {
	select {
	case <-h.exited:
		return true
	case <-time.After(wait):
		return false
	}
}

func replaceTestConfig(t *testing.T) config.Config {
	t.Helper()
	runDir := shortRunDir(t)
	t.Setenv("XDG_CACHE_HOME", runDir)
	cfg := config.Default()
	cfg.ListenAddr = "off"
	cfg.SocketPath = filepath.Join(runDir, "d.sock")
	cfg.DaemonIdle = time.Minute
	cfg.AuthToken = "replace-token"
	return cfg
}

func setBinaryVersion(t *testing.T, v string) {
	t.Helper()
	orig := version.Version
	version.Version = v
	t.Cleanup(func() { version.Version = orig })
}

func TestAttachOrStartReplacesOutdatedDaemon(t *testing.T) {
	for _, tc := range []struct {
		name         string
		withShutdown bool
	}{
		{"shutdown request", true},
		{"sigterm for daemons without the route", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := replaceTestConfig(t)
			old := startHelperDaemon(t, cfg, "0c45896", tc.withShutdown)

			setBinaryVersion(t, "0.1.1")
			// The replacement daemon is spawned from the test binary and must report the new version.
			t.Setenv("GO_DAEMON_TEST_HELPER", "1")
			t.Setenv("GO_DAEMON_TEST_VERSION", "0.1.1")
			exe, _ := os.Executable()

			c, err := AttachOrStart(t.Context(), cfg, exe)
			if err != nil {
				t.Fatalf("AttachOrStart should replace the outdated daemon: %v", err)
			}
			defer c.CloseIdleConnections()
			info, err := c.ProbeReadiness(t.Context())
			if err != nil {
				t.Fatalf("readiness after replace: %v", err)
			}
			if info.Version != "0.1.1" {
				t.Fatalf("daemon version after replace = %q, want 0.1.1", info.Version)
			}
			if !old.hasExited(5 * time.Second) {
				t.Fatalf("the outdated daemon process is still running")
			}

			res, err := StopDaemon(t.Context(), cfg)
			if err != nil {
				t.Fatalf("StopDaemon: %v", err)
			}
			if !res.Running || res.Method != "request" || res.Version != "0.1.1" {
				t.Fatalf("StopDaemon result = %+v", res)
			}
			st, err := Inspect(t.Context(), cfg, "0.1.1")
			if err != nil || st.Running {
				t.Fatalf("Inspect after stop = %+v, %v; want not running", st, err)
			}
		})
	}
}

func TestStopDaemonMethods(t *testing.T) {
	for _, tc := range []struct {
		name         string
		withShutdown bool
		wantMethod   string
	}{
		{"request", true, "request"},
		{"signal", false, "signal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := replaceTestConfig(t)
			old := startHelperDaemon(t, cfg, "0.1.0", tc.withShutdown)
			res, err := StopDaemon(t.Context(), cfg)
			if err != nil {
				t.Fatalf("StopDaemon: %v", err)
			}
			if res.Method != tc.wantMethod || res.PID != old.pid {
				t.Fatalf("StopDaemon = %+v, want method %s pid %d", res, tc.wantMethod, old.pid)
			}
			if !old.hasExited(2 * time.Second) {
				t.Fatalf("daemon process still running after StopDaemon returned")
			}
			again, err := StopDaemon(t.Context(), cfg)
			if err != nil || again.Running {
				t.Fatalf("second StopDaemon = %+v, %v; want not running", again, err)
			}
		})
	}
}

func TestAttachOrStartKeepsNewerAndExplicitDaemons(t *testing.T) {
	for _, tc := range []struct {
		name       string
		version    string
		args       func(cfg config.Config) []string
		wantAction Action
		wantInWarn string
	}{
		{
			name:    "newer daemon",
			version: "0.2.0",
			args: func(cfg config.Config) []string {
				return []string{"serve", "--listen", "off", "--socket", cfg.SocketPath, "--auto-started"}
			},
			wantAction: ActionKeepNewer,
			wantInWarn: "newer",
		},
		{
			name:    "explicitly started outdated daemon",
			version: "0.1.0",
			args: func(cfg config.Config) []string {
				return []string{"serve", "--socket", cfg.SocketPath, "--listen", "off"}
			},
			wantAction: ActionKeepExplicit,
			wantInWarn: "started explicitly",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := replaceTestConfig(t)
			running := startHelperDaemonArgs(t, cfg, tc.version, true, tc.args(cfg)...)
			setBinaryVersion(t, "0.1.1")
			exe, _ := os.Executable()

			c, err := AttachOrStart(t.Context(), cfg, exe)
			if err != nil {
				t.Fatalf("AttachOrStart should attach to the kept daemon: %v", err)
			}
			c.CloseIdleConnections()
			if running.hasExited(200 * time.Millisecond) {
				t.Fatalf("a %s must not be stopped", tc.name)
			}
			st, err := Inspect(t.Context(), cfg, "0.1.1")
			if err != nil || !st.Running || !st.Compatible || st.Action != tc.wantAction || !strings.Contains(st.Warning, tc.wantInWarn) {
				t.Fatalf("Inspect = %+v, %v", st, err)
			}
		})
	}
}

func TestIsAutoStartedArgs(t *testing.T) {
	t.Parallel()
	cases := []struct {
		args []string
		want bool
	}{
		{[]string{"/bin/webtile-search", "serve", "--listen", "off", "--socket", "/run/d.sock", "--daemon-idle", "30m0s"}, true},
		{[]string{"/bin/webtile-search", "serve", "--listen", "off", "--socket", "/run/d.sock", "--daemon-idle", "30m0s", "--auto-started"}, true},
		{[]string{"/bin/webtile-search", "serve", "--listen", "127.0.0.1:4244", "--daemon-idle", "30m0s", "--auto-started"}, true},
		{[]string{"/bin/webtile-search", "serve"}, false},
		{[]string{"/bin/webtile-search", "serve", "--listen", "127.0.0.1:4244"}, false},
		{[]string{"/bin/webtile-search", "mcp", "--auto-started"}, false},
		{nil, false},
	}
	for _, tc := range cases {
		if got := isAutoStartedArgs(tc.args); got != tc.want {
			t.Errorf("isAutoStartedArgs(%q) = %t, want %t", tc.args, got, tc.want)
		}
	}
}

func TestProcessArgsOfSelf(t *testing.T) {
	t.Parallel()
	got, err := processArgs(os.Getpid())
	if err != nil {
		t.Fatalf("processArgs: %v", err)
	}
	if len(got) != len(os.Args) || got[len(got)-1] != os.Args[len(os.Args)-1] {
		t.Fatalf("processArgs = %q, want %q", got, os.Args)
	}
}
