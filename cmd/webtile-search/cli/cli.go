// Package cli implements the webtile-search command-line interface and subcommand dispatch.
//
// Command output goes to stdout and logs/diagnostics go to stderr. In stdio MCP mode, stdout
// carries strictly JSON-RPC frames.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/webtile-oss/search/internal/brand"
	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
	"github.com/webtile-oss/search/internal/version"
)

// Exit codes returned by Run.
const (
	ExitOK          = 0
	ExitFailure     = 1
	ExitUsage       = 2
	ExitPartial     = 3
	ExitInterrupted = 130
)

// Runtime decouples CLI command execution from internal/app wiring.
type Runtime interface {
	GetService(ctx context.Context, cfg config.Config, standalone bool) (engine.Service, func(), error)
	RunServe(ctx context.Context, cfg config.Config, idle time.Duration) error
	RunMCP(ctx context.Context, cfg config.Config, standalone bool) error
	EgressStatus(ctx context.Context, cfg config.Config) (engine.EgressStatus, error)
	DuplicateWGKeys(configBaseDir string) ([]string, error)
	HTTPDoer(cfg config.Config) (engine.HTTPDoer, func(), error)
}

type commandSpec struct {
	name    string
	summary string
	run     func(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, rt Runtime) int
}

func registeredCommands() []commandSpec {
	return []commandSpec{
		{
			name:    "search",
			summary: "Search primary-source verticals and web metasearch engines.",
			run:     runSearch,
		},
		{
			name:    "lookup",
			summary: "Perform a direct primary-source entity lookup (package, repo, paper, wiki, llms_txt).",
			run:     runLookup,
		},
		{
			name:    "engines",
			summary: "List registered engines, health/circuit states, and sibling Webtile tools.",
			run:     runEngines,
		},
		{
			name:    "serve",
			summary: "Run the shared local HTTP REST + Streamable HTTP MCP + Unix socket daemon.",
			run:     runServe,
		},
		{
			name:    "mcp",
			summary: "Run the stdio MCP server (joins or starts the shared local daemon).",
			run:     runMCP,
		},
		{
			name:    "daemon",
			summary: "Show or stop the shared local daemon (status, stop).",
			run:     runDaemon,
		},
		{
			name:    "setup",
			summary: "Connect webtile-search MCP server and SKILL.md to coding agent harnesses.",
			run:     runSetup,
		},
		{
			name:    "doctor",
			summary: "Inspect config, credentials permissions, egress, duplicate WireGuard keys, and harnesses.",
			run:     runDoctor,
		},
		{
			name:    "egress",
			summary: "Inspect, initialize, or test outbound WireGuard egress.",
			run:     runEgress,
		},
		{
			name:    "searxng",
			summary: "Initialize a hardened local self-hosted SearXNG Docker Compose bundle (init).",
			run:     runSearXNG,
		},
		{
			name:    "update",
			summary: "Check for or install a SHA-256-verified release from GitHub.",
			run:     runUpdate,
		},
		{
			name:    "version",
			summary: "Print build version, commit, date, Go version, and platform.",
			run:     runVersion,
		},
		{
			name:    "help",
			summary: "Show command usage.",
			run:     runHelp,
		},
	}
}

func runHelp(_ context.Context, args []string, _ io.Reader, stdout, stderr io.Writer, _ Runtime) int {
	if len(args) > 0 {
		switch args[0] {
		case "search", "lookup", "engines", "serve", "mcp", "daemon", "setup", "doctor", "egress", "searxng", "update", "version", "help":
			printUsage(stdout)
			return ExitOK
		default:
			_, _ = fmt.Fprintf(stderr, "%s: unknown command %q\n", brand.BinaryName, args[0])
			return ExitUsage
		}
	}
	printUsage(stdout)
	return ExitOK
}

// Run parses top-level flags and dispatches the requested webtile-search subcommand.
func Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, rt Runtime) int {
	if stdin == nil {
		stdin = os.Stdin
	}
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}

	global := flag.NewFlagSet(brand.BinaryName, flag.ContinueOnError)
	global.SetOutput(io.Discard)
	helpShort := global.Bool("h", false, "show usage")
	helpLong := global.Bool("help", false, "show usage")
	versionShort := global.Bool("v", false, "print version")
	versionLong := global.Bool("version", false, "print version")

	if err := global.Parse(args); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return ExitUsage
	}
	if *helpShort || *helpLong {
		printUsage(stdout)
		return ExitOK
	}
	if *versionShort || *versionLong {
		return runVersion(ctx, global.Args(), stdin, stdout, stderr, rt)
	}

	rest := global.Args()
	if len(rest) == 0 {
		printUsage(stderr)
		return ExitUsage
	}
	name := rest[0]
	for _, c := range registeredCommands() {
		if c.name == name {
			return c.run(ctx, rest[1:], stdin, stdout, stderr, rt)
		}
	}
	_, _ = fmt.Fprintf(stderr, "%s: unknown command %q\n", brand.BinaryName, name)
	return ExitUsage
}

func runVersion(_ context.Context, args []string, _ io.Reader, stdout, stderr io.Writer, _ Runtime) int {
	fs := flag.NewFlagSet(brand.BinaryName+" version", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { printSubcommandUsage(stderr, "version [--json]", fs) }
	asJSON := fs.Bool("json", false, "print version metadata as JSON")

	pos, err := parseArgs(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if len(pos) > 0 {
		_, _ = fmt.Fprintf(stderr, "%s: version takes no positional arguments\n", brand.BinaryName)
		writeFailureJSON(stdout, *asJSON, serr.CodeInvalidRequest, "version takes no positional arguments")
		return ExitUsage
	}
	info := version.Current()
	if *asJSON {
		if err := writeJSON(stdout, info); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: encode json: %v\n", brand.BinaryName, err)
			return ExitFailure
		}
		return ExitOK
	}
	_, _ = fmt.Fprintln(stdout, versionLine(info))
	return ExitOK
}

// versionLine returns the version line that every Webtile product prints: the version, the commit, the build date, the Go
// version and the platform.
func versionLine(info version.Info) string {
	return fmt.Sprintf("%s %s (commit %s, built %s, %s, %s)", brand.BinaryName, info.Version, info.Commit, info.Date, info.GoVersion, info.Platform)
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprintf(w, "%s (%s) — %s\n\n", brand.ProductSearch.Title, brand.BinaryName, brand.Tagline)
	_, _ = fmt.Fprintln(w, "Usage:")
	_, _ = fmt.Fprintf(w, "  %s <command> [flags]\n\n", brand.BinaryName)
	_, _ = fmt.Fprintln(w, "Commands:")
	for _, c := range registeredCommands() {
		_, _ = fmt.Fprintf(w, "  %-10s %s\n", c.name, c.summary)
	}
}

func printSubcommandUsage(w io.Writer, synopsis string, fs *flag.FlagSet) {
	_, _ = fmt.Fprintf(w, "Usage:\n  %s %s\n\nFlags:\n", brand.BinaryName, synopsis)
	fs.PrintDefaults()
}

// jsonFailure is the one JSON object that a command with --json prints on stdout when it fails after its flags were parsed.
type jsonFailure struct {
	Success bool   `json:"success"`
	Code    string `json:"code"`
	Error   string `json:"error"`
}

// writeFailureJSON prints the failure object when asJSON is set: success false, the error code and the message without the
// code prefix. The stderr line of the command is printed separately and is unchanged.
func writeFailureJSON(w io.Writer, asJSON bool, code serr.Code, message string) {
	if !asJSON {
		return
	}
	_ = writeJSON(w, jsonFailure{Success: false, Code: string(code), Error: message})
}

// errorFailureJSON prints the failure object for err. Its code is the wire code of err, or fallback when err carries none.
func errorFailureJSON(w io.Writer, asJSON bool, fallback serr.Code, err error) {
	code, ok := serr.CodeOf(err)
	if !ok {
		code = fallback
	}
	writeFailureJSON(w, asJSON, code, strings.Replace(err.Error(), string(code)+": ", "", 1))
}

func exitForError(ctx context.Context, err error) int {
	if ctx != nil && errors.Is(ctx.Err(), context.Canceled) {
		return ExitInterrupted
	}
	if code, ok := serr.CodeOf(err); ok {
		switch code {
		case serr.CodeInvalidRequest, serr.CodeInvalidFilter, serr.CodeInvalidURL:
			return ExitUsage
		}
	}
	return ExitFailure
}
