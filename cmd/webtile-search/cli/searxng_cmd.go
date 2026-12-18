package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/webtile-oss/search/internal/brand"
	"github.com/webtile-oss/search/internal/searxnginit"
	"github.com/webtile-oss/search/internal/serr"
)

func runSearXNG(_ context.Context, args []string, _ io.Reader, stdout, stderr io.Writer, _ Runtime) int {
	usage := func(w io.Writer) {
		_, _ = fmt.Fprintf(w, "Usage:\n  %s searxng init [--dir <path>] [--port %d] [--force] [--with-valkey] [--json]\n\n", brand.BinaryName, searxnginit.DefaultPort)
		_, _ = fmt.Fprintln(w, "Subcommands:")
		_, _ = fmt.Fprintln(w, "  init    Generate a hardened loopback-only Docker Compose + settings.yml SearXNG bundle.")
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
	switch sub {
	case "init":
		return runSearXNGInit(args[1:], stdout, stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "%s: unknown searxng subcommand %q (expected init)\n", brand.BinaryName, sub)
		usage(stderr)
		return ExitUsage
	}
}

func runSearXNGInit(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(brand.BinaryName+" searxng init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		printSubcommandUsage(stderr, "searxng init [--dir <path>] [--port 8888] [--force] [--with-valkey] [--json]", fs)
	}

	dir := fs.String("dir", searxnginit.DefaultDir(), "output directory for compose.yml and searxng/settings.yml")
	port := fs.Int("port", searxnginit.DefaultPort, "loopback host port to bind (127.0.0.1:<port>:8080)")
	force := fs.Bool("force", false, "overwrite existing compose.yml and searxng/settings.yml")
	withValkey := fs.Bool("with-valkey", false, "include a Valkey sidecar and enable SearXNG limiter")
	asJSON := fs.Bool("json", false, "output structured JSON result")

	pos, err := parseArgs(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if len(pos) > 0 {
		_, _ = fmt.Fprintf(stderr, "%s: searxng init takes no positional arguments\n", brand.BinaryName)
		writeFailureJSON(stdout, *asJSON, serr.CodeInvalidRequest, "searxng init takes no positional arguments")
		return ExitUsage
	}

	res, err := searxnginit.Init(searxnginit.Options{
		Dir:        *dir,
		Port:       *port,
		Force:      *force,
		WithValkey: *withValkey,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: searxng init: %v\n", brand.BinaryName, err)
		errorFailureJSON(stdout, *asJSON, serr.CodeInternal, err)
		return ExitFailure
	}

	if *asJSON {
		return writeJSONResult(stdout, stderr, res)
	}

	_, _ = fmt.Fprintf(stdout, "Initialized self-hosted SearXNG bundle in %s\n", res.Dir)
	_, _ = fmt.Fprintf(stdout, "  compose:  %s\n", res.ComposePath)
	_, _ = fmt.Fprintf(stdout, "  settings: %s (mode 0600)\n", res.SettingsPath)
	if res.WithValkey {
		_, _ = fmt.Fprintln(stdout, "  valkey:   enabled (internal sidecar + limiter)")
	}
	_, _ = fmt.Fprintln(stdout)
	_, _ = fmt.Fprintln(stdout, "Next steps:")
	_, _ = fmt.Fprintf(stdout, "  1. Start SearXNG (Docker or Podman):\n       docker compose -f %q up -d\n", res.ComposePath)
	_, _ = fmt.Fprintf(stdout, "  2. Point %s at your local instance:\n       export %s=%s\n", brand.BinaryName, brand.EnvVar("SEARXNG_URL"), res.BaseURL)
	_, _ = fmt.Fprintf(stdout, "     Or persist in config.toml:\n       searxng_urls = [%q]\n", res.BaseURL)
	_, _ = fmt.Fprintf(stdout, "  3. Verify pinning and health:\n       %s doctor\n", brand.BinaryName)
	return ExitOK
}
