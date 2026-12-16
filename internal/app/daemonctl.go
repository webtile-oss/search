package app

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/webtile-oss/search/cmd/webtile-search/cli"
	"github.com/webtile-oss/search/internal/brand"
	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/daemon"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/mcpserver"
	"github.com/webtile-oss/search/internal/version"
)

// mcpCheckTimeout bounds the doctor MCP check, which may start or replace the daemon.
const mcpCheckTimeout = 45 * time.Second

var _ cli.DaemonController = (*Runtime)(nil)

// DaemonStatus reports the shared daemon's version and whether this binary accepts it, without
// starting or stopping anything.
func (r *Runtime) DaemonStatus(ctx context.Context, cfg config.Config) (daemon.Status, error) {
	return daemon.Inspect(ctx, cfg, version.Version)
}

// DaemonEngines inspects engine health and active cooldowns on an already-running compatible daemon.
// It never starts, stops, or replaces a daemon.
func (r *Runtime) DaemonEngines(ctx context.Context, cfg config.Config) (engine.EnginesResult, error) {
	return daemon.InspectEngines(ctx, cfg)
}

// DaemonStop stops the shared daemon and waits for its process to exit.
func (r *Runtime) DaemonStop(ctx context.Context, cfg config.Config) (daemon.StopResult, error) {
	return daemon.StopDaemon(ctx, cfg)
}

// CheckMCP runs "<binary> mcp" as a harness does, completes the MCP handshake, lists the tools and
// calls the engines tool, which needs the shared daemon. A tool error fails the check with its message.
func (r *Runtime) CheckMCP(ctx context.Context) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, mcpCheckTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, r.exePath(), "mcp") //nolint:gosec // G204: the current binary with a fixed argument.
	var stderr strings.Builder
	cmd.Stderr = &limitedWriter{w: &stderr, n: 4 << 10}
	client := mcp.NewClient(&mcp.Implementation{Name: brand.BinaryName + "-doctor", Version: version.Version}, nil)
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		return 0, mcpCheckError("MCP handshake failed", err, stderr.String())
	}
	defer func() { _ = session.Close() }()

	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		return 0, mcpCheckError("listing MCP tools failed", err, stderr.String())
	}
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: mcpserver.ToolEngines, Arguments: map[string]any{}})
	if err != nil {
		return len(tools.Tools), mcpCheckError("calling the engines tool failed", err, stderr.String())
	}
	if res.IsError {
		msg := ""
		for _, c := range res.Content {
			if t, ok := c.(*mcp.TextContent); ok {
				msg += t.Text
			}
		}
		return len(tools.Tools), fmt.Errorf("the engines tool returned an error: %s", msg)
	}
	return len(tools.Tools), nil
}

func mcpCheckError(what string, err error, stderr string) error {
	stderr = strings.TrimSpace(stderr)
	if stderr == "" {
		return fmt.Errorf("%s: %w", what, err)
	}
	if i := strings.LastIndex(stderr, "\n"); i >= 0 {
		stderr = stderr[i+1:]
	}
	return errors.Join(fmt.Errorf("%s: %w", what, err), fmt.Errorf("mcp stderr: %s", stderr))
}

// limitedWriter keeps at most n bytes and drops the rest without failing the writer.
type limitedWriter struct {
	w *strings.Builder
	n int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if room := l.n - l.w.Len(); room > 0 {
		if len(p) > room {
			l.w.Write(p[:room])
		} else {
			l.w.Write(p)
		}
	}
	return len(p), nil
}
