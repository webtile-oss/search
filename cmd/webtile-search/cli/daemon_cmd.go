package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/webtile-oss/search/internal/brand"
	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/daemon"
	"github.com/webtile-oss/search/internal/serr"
)

// DaemonController is implemented by runtimes that can inspect and stop the shared daemon. It is an
// optional extension of Runtime, so test runtimes without it still satisfy Runtime.
type DaemonController interface {
	DaemonStatus(ctx context.Context, cfg config.Config) (daemon.Status, error)
	DaemonStop(ctx context.Context, cfg config.Config) (daemon.StopResult, error)
	// CheckMCP starts "<binary> mcp" as a harness would, completes the MCP handshake and calls one
	// tool that needs the daemon. It returns the number of tools listed.
	CheckMCP(ctx context.Context) (int, error)
}

func runDaemon(ctx context.Context, args []string, _ io.Reader, stdout, stderr io.Writer, rt Runtime) int {
	usage := func(w io.Writer) {
		_, _ = fmt.Fprintf(w, "Usage: %s daemon <status|stop> [--json]\n\n", brand.BinaryName)
		_, _ = fmt.Fprintln(w, "  status  Show whether the shared daemon runs, its version, and whether this binary accepts it.")
		_, _ = fmt.Fprintln(w, "  stop    Stop the shared daemon; the next search or MCP start launches a fresh one.")
	}
	if len(args) == 0 {
		usage(stderr)
		return ExitUsage
	}
	sub := args[0]
	if sub == "-h" || sub == "--help" || sub == "help" {
		usage(stdout)
		return ExitOK
	}
	if sub != "status" && sub != "stop" {
		_, _ = fmt.Fprintf(stderr, "%s: unknown daemon command %q\n", brand.BinaryName, sub)
		usage(stderr)
		return ExitUsage
	}

	fs := flag.NewFlagSet(brand.BinaryName+" daemon "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { printSubcommandUsage(stderr, "daemon "+sub+" [--json]", fs) }
	asJSON := fs.Bool("json", false, "print the result as JSON")
	cfgFlags := bindCommonConfigFlags(fs, false)
	pos, err := parseArgs(fs, args[1:])
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if len(pos) > 0 {
		_, _ = fmt.Fprintf(stderr, "%s: daemon %s takes no positional arguments\n", brand.BinaryName, sub)
		writeFailureJSON(stdout, *asJSON, serr.CodeInvalidRequest, "daemon "+sub+" takes no positional arguments")
		return ExitUsage
	}
	cfg, err := cfgFlags.resolve(fs, false)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		errorFailureJSON(stdout, *asJSON, serr.CodeInvalidRequest, err)
		return ExitUsage
	}
	dc, ok := rt.(DaemonController)
	if !ok {
		_, _ = fmt.Fprintf(stderr, "%s: runtime cannot control the daemon\n", brand.BinaryName)
		writeFailureJSON(stdout, *asJSON, serr.CodeInternal, "runtime cannot control the daemon")
		return ExitFailure
	}

	if sub == "status" {
		st, err := dc.DaemonStatus(ctx, cfg)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: daemon status: %v\n", brand.BinaryName, err)
			errorFailureJSON(stdout, *asJSON, serr.CodeInternal, err)
			return exitForError(ctx, err)
		}
		if *asJSON {
			return writeJSONResult(stdout, stderr, st)
		}
		switch {
		case !st.Running:
			_, _ = fmt.Fprintf(stdout, "daemon: not running (%s)\n", st.Endpoint)
		case st.Compatible && st.Warning != "":
			_, _ = fmt.Fprintf(stdout, "daemon: running version %s at %s; %s\n", st.Version, st.Endpoint, st.Warning)
		case st.Compatible:
			_, _ = fmt.Fprintf(stdout, "daemon: running version %s at %s\n", st.Version, st.Endpoint)
		default:
			_, _ = fmt.Fprintf(stdout, "daemon: running version %s at %s, not usable by this binary: %s\n", st.Version, st.Endpoint, st.Problem)
		}
		if st.Running && !st.Compatible {
			return ExitFailure
		}
		return ExitOK
	}

	res, err := dc.DaemonStop(ctx, cfg)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: daemon stop: %v\n", brand.BinaryName, err)
		errorFailureJSON(stdout, *asJSON, serr.CodeInternal, err)
		return exitForError(ctx, err)
	}
	if *asJSON {
		return writeJSONResult(stdout, stderr, res)
	}
	if !res.Running {
		_, _ = fmt.Fprintln(stdout, "daemon: not running")
		return ExitOK
	}
	pid := ""
	if res.PID > 0 {
		pid = fmt.Sprintf(", pid %d", res.PID)
	}
	_, _ = fmt.Fprintf(stdout, "daemon: stopped version %s (%s%s)\n", res.Version, res.Method, pid)
	return ExitOK
}

// SetupFallbackNotice returns the line that a command writes to stderr when it answers in its own process because the
// shared daemon's directory, lock or socket cannot be prepared on this machine. It names the cause and the fix.
func SetupFallbackNotice(cause error) string {
	return fmt.Sprintf("%s: the shared daemon cannot be used on this machine (%v); answering in this process. "+
		"To share the daemon, point XDG_RUNTIME_DIR/XDG_CACHE_HOME at a writable private directory.", brand.BinaryName, cause)
}

func writeJSONResult(stdout, stderr io.Writer, v any) int {
	if err := writeJSON(stdout, v); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: encode json: %v\n", brand.BinaryName, err)
		return ExitFailure
	}
	return ExitOK
}
