package cli

import (
	"bytes"
	"context"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
)

// TestSocketPathOverTheLimitIsRefusedBeforeAnyDaemonStarts checks that a Unix socket path that the kernel would reject
// is a usage error that names the limit, for every command that takes it from --socket or from the environment, and that
// no command reaches the runtime, which is where a daemon would start.
func TestSocketPathOverTheLimitIsRefusedBeforeAnyDaemonStarts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows serves TCP only")
	}
	long := "/" + strings.Repeat("s", config.MaxSocketPath(runtime.GOOS))

	tests := []struct {
		name string
		args []string
		env  string
	}{
		{name: "search flag", args: []string{"search", "--socket", long, "go"}},
		{name: "search environment variable", args: []string{"search", "go"}, env: long},
		{name: "lookup flag", args: []string{"lookup", "--socket", long, "package", "left-pad"}},
		{name: "engines flag", args: []string{"engines", "--socket", long}},
		{name: "mcp flag", args: []string{"mcp", "--socket", long}},
		{name: "mcp environment variable", args: []string{"mcp"}, env: long},
		{name: "daemon status flag", args: []string{"daemon", "status", "--socket", long}},
		{name: "daemon stop flag", args: []string{"daemon", "stop", "--socket", long}},
		{name: "serve flag", args: []string{"serve", "--listen", "off", "--socket", long}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.env != "" {
				t.Setenv("WEBTILE_SEARCH_SOCKET", tt.env)
			}
			rt := &fakeDaemonRuntime{}
			rt.getServiceFn = func(context.Context, config.Config, bool) (engine.Service, func(), error) {
				t.Error("GetService was called for a socket path that cannot bind")
				return nil, func() {}, nil
			}
			rt.runMCPFn = func(context.Context, config.Config, bool) error {
				t.Error("RunMCP was called for a socket path that cannot bind")
				return nil
			}
			rt.runServeFn = func(context.Context, config.Config, time.Duration) error {
				t.Error("RunServe was called for a socket path that cannot bind")
				return nil
			}
			var stdout, stderr bytes.Buffer
			code := Run(t.Context(), tt.args, nil, &stdout, &stderr, rt)
			if code != ExitUsage {
				t.Fatalf("exit code = %d, want %d (stderr %q)", code, ExitUsage, stderr.String())
			}
			if !strings.Contains(stderr.String(), "longer than the") || !strings.Contains(stderr.String(), "--socket") {
				t.Fatalf("stderr = %q, want the socket path limit named", stderr.String())
			}
			if stdout.Len() != 0 {
				t.Fatalf("stdout = %q, want empty", stdout.String())
			}
		})
	}
}

// TestStandaloneCommandsIgnoreTheSocketPath checks that a standalone run, which never uses the daemon, is not refused for
// a socket path that it does not use.
func TestStandaloneCommandsIgnoreTheSocketPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows serves TCP only")
	}
	long := "/" + strings.Repeat("s", config.MaxSocketPath(runtime.GOOS))
	rt := &fakeDaemonRuntime{}
	var stdout, stderr bytes.Buffer
	if code := Run(t.Context(), []string{"mcp", "--standalone", "--socket", long}, nil, &stdout, &stderr, rt); code != ExitOK {
		t.Fatalf("mcp --standalone with a long socket path = %d, want %d (stderr %q)", code, ExitOK, stderr.String())
	}
}
