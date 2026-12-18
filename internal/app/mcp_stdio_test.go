package app_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/webtile-oss/search/internal/app"
	"github.com/webtile-oss/search/internal/config"
)

const (
	mcpInitialize  = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}` + "\n"
	mcpInitialized = `{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n"
	mcpToolsList   = `{"jsonrpc":"2.0","id":2,"method":"tools/list"}` + "\n"
	mcpEnginesCall = `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"engines","arguments":{}}}` + "\n"
)

// runMCPOnPipe runs rt.RunMCP with stdin holding input and then closed, as a client does that pipes its requests, and
// returns what RunMCP wrote to stdout. It replaces os.Stdin and os.Stdout for the call, so callers must not run in parallel.
func runMCPOnPipe(t *testing.T, rt *app.Runtime, cfg config.Config, standalone bool, input string) (string, error) {
	t.Helper()
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pw.WriteString(input); err != nil {
		t.Fatal(err)
	}
	_ = pw.Close()
	outPath := filepath.Join(t.TempDir(), "stdout")
	out, err := os.Create(outPath) //nolint:gosec // G304: test capture file under t.TempDir().
	if err != nil {
		t.Fatal(err)
	}
	origStdin, origStdout := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = pr, out
	defer func() {
		os.Stdin, os.Stdout = origStdin, origStdout
		_ = pr.Close()
		_ = out.Close()
	}()

	runErr := rt.RunMCP(t.Context(), cfg, standalone)
	data, readErr := os.ReadFile(outPath) //nolint:gosec // G304: test capture file under t.TempDir().
	if readErr != nil {
		t.Fatal(readErr)
	}
	return string(data), runErr
}

func responseIDs(t *testing.T, stdout string) []int {
	t.Helper()
	var ids []int
	for line := range strings.SplitSeq(strings.TrimSpace(stdout), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var frame struct {
			ID int `json:"id"`
		}
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			t.Fatalf("stdout line is not JSON: %q", line)
		}
		ids = append(ids, frame.ID)
	}
	return ids
}

// TestRunMCPStandaloneDeliversEveryResponseWhenStdinEndsAtOnce pipes initialize, tools/list and a tool call into the
// standalone MCP server and closes stdin straight away. The server must answer all three before it returns.
func TestRunMCPStandaloneDeliversEveryResponseWhenStdinEndsAtOnce(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cfg := config.Default()
	cfg.ListenAddr = "off"
	cfg.UpdateCheckEnv = "off"
	cfg.SpillDir = t.TempDir()
	rt := app.NewRuntimeWithOptions(app.WithRuntimeHTTPDoer(mockUpstreamDoer()))
	rt.LogOut = &strings.Builder{}

	stdout, err := runMCPOnPipe(t, rt, cfg, true, mcpInitialize+mcpInitialized+mcpToolsList+mcpEnginesCall)
	if err != nil {
		t.Fatalf("RunMCP: %v", err)
	}
	ids := responseIDs(t, stdout)
	if len(ids) != 3 {
		t.Fatalf("stdout carried responses with ids %v, want 1, 2 and 3:\n%s", ids, stdout)
	}
	for _, want := range []int{1, 2, 3} {
		found := false
		for _, id := range ids {
			found = found || id == want
		}
		if !found {
			t.Errorf("no response with id %d in %v", want, ids)
		}
	}
}

// fakeDaemonBinary writes a script that records each start in a marker file, and returns its path and the marker path.
// It stands in for the binary that a client spawns as the shared daemon.
func fakeDaemonBinary(t *testing.T) (exe, marker string) {
	t.Helper()
	dir := t.TempDir()
	marker = filepath.Join(dir, "started")
	exe = filepath.Join(dir, "fake-daemon")
	script := "#!/bin/sh\necho started >> '" + marker + "'\nexit 0\n"
	if err := os.WriteFile(exe, []byte(script), 0o700); err != nil { //nolint:gosec // G306: the fake binary has to be executable.
		t.Fatal(err)
	}
	return exe, marker
}

// TestRunMCPStartsNoDaemonBeforeTheFirstToolCall pipes only initialize and tools/list into the shared-daemon MCP server.
// A client that lists the tools without calling one must not start a daemon, and a later tool call must try to.
func TestRunMCPStartsNoDaemonBeforeTheFirstToolCall(t *testing.T) {
	if os.PathSeparator != '/' {
		t.Skip("the fake daemon binary is a shell script")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", "")
	short, err := os.MkdirTemp("", "ws")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(short) })

	cfg := config.Default()
	cfg.ListenAddr = "off"
	cfg.UpdateCheckEnv = "off"
	cfg.SocketPath = filepath.Join(short, "d.sock")
	cfg.SpillDir = filepath.Join(short, "spill")
	exe, marker := fakeDaemonBinary(t)

	rt := app.NewRuntime()
	rt.ExePath = exe
	rt.LogOut = &strings.Builder{}

	stdout, err := runMCPOnPipe(t, rt, cfg, false, mcpInitialize+mcpInitialized+mcpToolsList)
	if err != nil {
		t.Fatalf("RunMCP: %v", err)
	}
	if ids := responseIDs(t, stdout); len(ids) != 2 {
		t.Fatalf("initialize and tools/list produced responses %v, want 2:\n%s", ids, stdout)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("initialize and tools/list started a daemon; the daemon must start on the first tool call")
	}

	stdout, err = runMCPOnPipe(t, rt, cfg, false, mcpInitialize+mcpInitialized+mcpEnginesCall)
	if err != nil {
		t.Fatalf("RunMCP: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("the tool call did not try to start the daemon: %v\nstdout:\n%s", err, stdout)
	}
	if !strings.Contains(stdout, "DAEMON_UNAVAILABLE") {
		t.Errorf("the tool call did not report the unreachable daemon:\n%s", stdout)
	}
}

// TestRunMCPAnswersInThisProcessWhenTheDaemonDirectoryIsUnusable makes the daemon's directory unusable: the socket's parent
// is a regular file. The MCP server must still answer its tool calls in this process, and it must write the cause and the
// fix once, not once per call.
func TestRunMCPAnswersInThisProcessWhenTheDaemonDirectoryIsUnusable(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", "")
	// A short directory keeps the socket path within the Unix socket limit, so the setup check is reached.
	short, err := os.MkdirTemp("", "ws")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(short) })
	blocker := filepath.Join(short, "f")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.ListenAddr = "off"
	cfg.UpdateCheckEnv = "off"
	cfg.SocketPath = filepath.Join(blocker, "d.sock")
	cfg.SpillDir = t.TempDir()
	rt := app.NewRuntimeWithOptions(app.WithRuntimeHTTPDoer(mockUpstreamDoer()))
	logs := &strings.Builder{}
	rt.LogOut = logs

	secondCall := `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"engines","arguments":{}}}` + "\n"
	stdout, err := runMCPOnPipe(t, rt, cfg, false, mcpInitialize+mcpInitialized+mcpEnginesCall+secondCall)
	if err != nil {
		t.Fatalf("RunMCP: %v", err)
	}
	if ids := responseIDs(t, stdout); len(ids) != 3 {
		t.Fatalf("responses with ids %v, want 1, 3 and 4:\n%s", ids, stdout)
	}
	if strings.Contains(stdout, "DAEMON_UNAVAILABLE") {
		t.Errorf("a tool call failed with the unusable daemon directory instead of answering in this process:\n%s", stdout)
	}
	if strings.Contains(stdout, `"isError":true`) {
		t.Errorf("a tool call returned an error:\n%s", stdout)
	}
	if n := strings.Count(logs.String(), "answering in this process"); n != 1 {
		t.Errorf("the setup notice was written %d times, want once; log:\n%s", n, logs.String())
	}
	if !strings.Contains(logs.String(), "must be a real directory") || !strings.Contains(logs.String(), "XDG_RUNTIME_DIR/XDG_CACHE_HOME") {
		t.Errorf("the notice does not name the cause and the fix:\n%s", logs.String())
	}
}
