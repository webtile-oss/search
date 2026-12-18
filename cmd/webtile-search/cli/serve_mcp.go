package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/webtile-oss/search/internal/brand"
	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/egress"
	"github.com/webtile-oss/search/internal/serr"
	"github.com/webtile-oss/search/internal/setup"
	"github.com/webtile-oss/search/internal/update"
	"github.com/webtile-oss/search/internal/updatecheck"
	"github.com/webtile-oss/search/internal/version"
)

var (
	setupEnvFactory = setup.DefaultEnv
	getenv          = os.Getenv
)

func runServe(ctx context.Context, args []string, _ io.Reader, _, stderr io.Writer, rt Runtime) int {
	fs := flag.NewFlagSet(brand.BinaryName+" serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { printSubcommandUsage(stderr, "serve [flags]", fs) }

	def := config.Default()
	listen := fs.String("listen", def.ListenAddr, "HTTP listen address (or off for Unix socket only)")
	socket := fs.String("socket", def.SocketPath, "Unix domain socket path")
	authToken := fs.String("auth-token", "", "Bearer token for HTTP listener")
	var allowedHosts csvStringList
	fs.Var(&allowedHosts, "allowed-host", "allowed HTTP Host header values (repeatable or comma-separated)")
	daemonIdle := fs.Duration("daemon-idle", def.DaemonIdle, "idle shutdown timeout (0 disables)")
	autoStarted := fs.Bool("auto-started", false, "internal: set when a client starts the daemon on demand")
	cacheMB := fs.Int("cache-mb", def.CacheMB, "in-memory LRU cache size in MiB (0..256)")
	tlsProfile := fs.String("tls-profile", string(def.TLSProfile), "Tier B TLS profile: chrome, firefox, or std")
	egressMode := fs.String("egress", string(def.Egress), "outbound egress mode: direct or wireguard")
	wgConfig := fs.String("wg-config", def.WGConfigPath, "WireGuard configuration file path")
	allowPrivate := fs.Bool("allow-private", def.AllowPrivate, "allow private/loopback upstream targets")
	logLevel := fs.String("log-level", def.LogLevel, "log level: debug, info, warn, or error")
	logQueries := fs.Bool("log-queries", def.LogQueries, "include raw query text in logs (default logs per-process HMAC hashes only)")

	pos, err := parseArgs(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if len(pos) > 0 {
		_, _ = fmt.Fprintf(stderr, "%s: serve takes no positional arguments\n", brand.BinaryName)
		return ExitUsage
	}

	cfg, err := loadConfigFromEnv()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return ExitUsage
	}
	explicit := visitedFlags(fs)
	if explicit["listen"] {
		cfg.ListenAddr = strings.TrimSpace(*listen)
	}
	if explicit["socket"] {
		cfg.SocketPath = strings.TrimSpace(*socket)
	}
	if explicit["auth-token"] {
		cfg.AuthToken = strings.TrimSpace(*authToken)
	}
	if len(allowedHosts) > 0 {
		cfg.AllowedHosts = allowedHosts
	}
	if explicit["daemon-idle"] {
		cfg.DaemonIdle = *daemonIdle
	}
	cfg.AutoStarted = *autoStarted
	if explicit["cache-mb"] {
		cfg.CacheMB = *cacheMB
	}
	if explicit["tls-profile"] {
		cfg.TLSProfile = config.TLSProfile(strings.ToLower(strings.TrimSpace(*tlsProfile)))
	}
	if explicit["egress"] {
		cfg.Egress = config.EgressMode(strings.ToLower(strings.TrimSpace(*egressMode)))
	}
	if explicit["wg-config"] {
		cfg.WGConfigPath = strings.TrimSpace(*wgConfig)
	}
	if explicit["allow-private"] {
		cfg.AllowPrivate = *allowPrivate
	}
	if explicit["log-level"] {
		cfg.LogLevel = strings.ToLower(strings.TrimSpace(*logLevel))
	}
	if explicit["log-queries"] {
		cfg.LogQueries = *logQueries
	}
	if err := cfg.Validate(); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return ExitUsage
	}
	if err := cfg.ValidateSocket(); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return ExitUsage
	}

	if rt == nil {
		_, _ = fmt.Fprintf(stderr, "%s: runtime is not configured\n", brand.BinaryName)
		return ExitFailure
	}
	if err := rt.RunServe(ctx, cfg, cfg.DaemonIdle); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: serve: %v\n", brand.BinaryName, err)
		return exitForError(ctx, err)
	}
	return ExitOK
}

func runMCP(ctx context.Context, args []string, _ io.Reader, _, stderr io.Writer, rt Runtime) int {
	fs := flag.NewFlagSet(brand.BinaryName+" mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { printSubcommandUsage(stderr, "mcp [flags]", fs) }

	standalone := fs.Bool("standalone", false, "run MCP in-process without joining or starting a shared daemon")
	cfgFlags := bindCommonConfigFlags(fs, false)

	pos, err := parseArgs(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if len(pos) > 0 {
		_, _ = fmt.Fprintf(stderr, "%s: mcp takes no positional arguments\n", brand.BinaryName)
		return ExitUsage
	}
	cfg, err := cfgFlags.resolve(fs, *standalone)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return ExitUsage
	}
	if rt == nil {
		_, _ = fmt.Fprintf(stderr, "%s: runtime is not configured\n", brand.BinaryName)
		return ExitFailure
	}
	if err := rt.RunMCP(ctx, cfg, *standalone); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: mcp: %v\n", brand.BinaryName, err)
		return exitForError(ctx, err)
	}
	return ExitOK
}

func runSetup(ctx context.Context, args []string, _ io.Reader, stdout, stderr io.Writer, _ Runtime) int {
	fs := flag.NewFlagSet(brand.BinaryName+" setup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { printSubcommandUsage(stderr, "setup [flags]", fs) }

	harness := fs.String("harness", "", "comma-separated harnesses (claude,agy,codex,grok,cursor,pi,opencode,all)")
	yes := fs.Bool("yes", false, "apply changes without prompting")
	dryRun := fs.Bool("dry-run", false, "preview planned commands and file changes without applying")
	undo := fs.Bool("undo", false, "remove webtile-search MCP registration, managed SKILL.md, and update-check setting")
	updateCheck := fs.String("update-check", "", "set daily release check preference: on or off")
	allowRoot := fs.Bool("allow-root", false, "permit running setup as root")
	skill := fs.String("skill", setup.SkillScopeUser, "where to manage SKILL.md: user, project, or off")
	piExposure := fs.String("pi-exposure", "", "Pi MCP exposure mode: codemode, deferred, direct, or hidden (empty uses Pi default)")

	pos, err := parseArgs(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if len(pos) > 0 {
		_, _ = fmt.Fprintf(stderr, "%s: setup takes no positional arguments\n", brand.BinaryName)
		return ExitUsage
	}
	return setup.Run(ctx, setup.Options{
		Yes:         *yes,
		DryRun:      *dryRun,
		Undo:        *undo,
		AllowRoot:   *allowRoot,
		Harness:     strings.TrimSpace(*harness),
		UpdateCheck: strings.ToLower(strings.TrimSpace(*updateCheck)),
		Skill:       strings.ToLower(strings.TrimSpace(*skill)),
		PiExposure:  strings.ToLower(strings.TrimSpace(*piExposure)),
	}, setupEnvFactory(), stdout, stderr)
}

func runEgress(ctx context.Context, args []string, _ io.Reader, stdout, stderr io.Writer, rt Runtime) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		_, _ = fmt.Fprintf(stderr, "Usage:\n  %s egress <status|init|test|direct|wireguard> [flags]\n", brand.BinaryName)
		if len(args) > 0 {
			return ExitOK
		}
		return ExitUsage
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "status":
		return runEgressStatus(ctx, rest, stdout, stderr, rt)
	case "init":
		return runEgressInit(rest, stdout, stderr)
	case "test":
		return runEgressTest(ctx, rest, stdout, stderr, rt)
	case "direct":
		return runEgressDirect(rest, stdout, stderr)
	case "wireguard":
		return runEgressWireGuard(rest, stdout, stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "%s: unknown egress subcommand %q (expected status, init, test, direct, or wireguard)\n", brand.BinaryName, sub)
		return ExitUsage
	}
}

func runEgressStatus(ctx context.Context, args []string, stdout, stderr io.Writer, rt Runtime) int {
	fs := flag.NewFlagSet(brand.BinaryName+" egress status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "output JSON")
	cfgFlags := bindCommonConfigFlags(fs, false)
	pos, err := parseArgs(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if len(pos) > 0 {
		_, _ = fmt.Fprintf(stderr, "%s: egress status takes no positional arguments\n", brand.BinaryName)
		writeFailureJSON(stdout, *asJSON, serr.CodeInvalidRequest, "egress status takes no positional arguments")
		return ExitUsage
	}
	cfg, err := cfgFlags.resolve(fs, true)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		errorFailureJSON(stdout, *asJSON, serr.CodeInternal, err)
		return ExitUsage
	}
	if rt == nil {
		_, _ = fmt.Fprintf(stderr, "%s: runtime is not configured\n", brand.BinaryName)
		writeFailureJSON(stdout, *asJSON, serr.CodeInternal, "runtime is not configured")
		return ExitFailure
	}
	st, err := rt.EgressStatus(ctx, cfg)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: egress status: %v\n", brand.BinaryName, err)
		errorFailureJSON(stdout, *asJSON, serr.CodeInternal, err)
		return exitForError(ctx, err)
	}
	if *asJSON {
		if err := writeJSON(stdout, st); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: encode json: %v\n", brand.BinaryName, err)
			return ExitFailure
		}
	} else {
		_, _ = fmt.Fprintf(stdout, "mode: %s | healthy: %t", st.Mode, st.Healthy)
		if st.Detail != "" {
			_, _ = fmt.Fprintf(stdout, " | %s", st.Detail)
		}
		_, _ = fmt.Fprintln(stdout)
		if len(st.DuplicateKeyPaths) > 0 {
			_, _ = fmt.Fprintf(stdout, "WARN duplicate WireGuard keys: %s\n", strings.Join(st.DuplicateKeyPaths, ", "))
		}
	}
	if !st.Healthy {
		return ExitFailure
	}
	return ExitOK
}

func runEgressInit(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(brand.BinaryName+" egress init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	def := config.Default()
	wgPath := fs.String("wg-config", def.WGConfigPath, "WireGuard configuration file path")
	force := fs.Bool("force", false, "overwrite existing WireGuard configuration file")

	pos, err := parseArgs(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if len(pos) > 0 {
		_, _ = fmt.Fprintf(stderr, "%s: egress init takes no positional arguments\n", brand.BinaryName)
		return ExitUsage
	}
	target := strings.TrimSpace(*wgPath)
	if target == "" {
		_, _ = fmt.Fprintf(stderr, "%s: --wg-config path is empty\n", brand.BinaryName)
		return ExitUsage
	}
	if info, err := os.Lstat(target); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			_, _ = fmt.Fprintf(stderr, "%s: refusing symlink target %s\n", brand.BinaryName, target)
			return ExitFailure
		}
		if !*force {
			_, _ = fmt.Fprintf(stderr, "%s: %s already exists (use --force to overwrite)\n", brand.BinaryName, target)
			return ExitFailure
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return ExitFailure
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return ExitFailure
	}
	tmpl := `[Interface]
PrivateKey = <generate-a-unique-key-for-webtile-search>
Address = 10.0.0.2/32
DNS = 1.1.1.1

[Peer]
PublicKey = <peer-public-key>
Endpoint = <peer-host:port>
AllowedIPs = 0.0.0.0/0, ::/0
`
	if err := os.WriteFile(target, []byte(tmpl), 0o600); err != nil { //nolint:gosec // 0600 WireGuard template at validated target.
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return ExitFailure
	}
	_, _ = fmt.Fprintf(stdout, "wrote WireGuard template (0600) to %s\n", target)
	_, _ = fmt.Fprintf(stdout, "note: generate a keypair dedicated to webtile-search; never reuse keys across Webtile products.\n")
	return ExitOK
}

func runEgressTest(ctx context.Context, args []string, stdout, stderr io.Writer, rt Runtime) int {
	fs := flag.NewFlagSet(brand.BinaryName+" egress test", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "output JSON")
	cfgFlags := bindCommonConfigFlags(fs, false)
	pos, err := parseArgs(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if len(pos) > 0 {
		_, _ = fmt.Fprintf(stderr, "%s: egress test takes no positional arguments\n", brand.BinaryName)
		writeFailureJSON(stdout, *asJSON, serr.CodeInvalidRequest, "egress test takes no positional arguments")
		return ExitUsage
	}
	cfg, err := cfgFlags.resolve(fs, true)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		errorFailureJSON(stdout, *asJSON, serr.CodeInternal, err)
		return ExitUsage
	}
	if rt == nil {
		_, _ = fmt.Fprintf(stderr, "%s: runtime is not configured\n", brand.BinaryName)
		writeFailureJSON(stdout, *asJSON, serr.CodeInternal, "runtime is not configured")
		return ExitFailure
	}
	st, err := rt.EgressStatus(ctx, cfg)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: egress test: %v\n", brand.BinaryName, err)
		errorFailureJSON(stdout, *asJSON, serr.CodeInternal, err)
		return exitForError(ctx, err)
	}
	if *asJSON {
		if err := writeJSON(stdout, st); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: encode json: %v\n", brand.BinaryName, err)
			return ExitFailure
		}
	} else {
		_, _ = fmt.Fprintf(stdout, "egress test (%s): healthy=%t", st.Mode, st.Healthy)
		if st.Detail != "" {
			_, _ = fmt.Fprintf(stdout, " (%s)", st.Detail)
		}
		_, _ = fmt.Fprintln(stdout)
	}
	if !st.Healthy {
		return ExitFailure
	}
	return ExitOK
}

func runEgressDirect(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(brand.BinaryName+" egress direct", flag.ContinueOnError)
	fs.SetOutput(stderr)
	pos, err := parseArgs(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if len(pos) > 0 {
		_, _ = fmt.Fprintf(stderr, "%s: egress direct takes no positional arguments\n", brand.BinaryName)
		return ExitUsage
	}
	cfg, err := loadConfigFromEnv()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return ExitUsage
	}
	if err := config.SaveConfigKey(cfg.ConfigPath, "egress", string(config.EgressDirect)); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: save config: %v\n", brand.BinaryName, err)
		return ExitFailure
	}
	_, _ = fmt.Fprintf(stdout, "egress mode set to direct in %s\n", cfg.ConfigPath)
	return ExitOK
}

func runEgressWireGuard(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(brand.BinaryName+" egress wireguard", flag.ContinueOnError)
	fs.SetOutput(stderr)
	def := config.Default()
	wgFlag := fs.String("wg-config", def.WGConfigPath, "WireGuard configuration file path")
	pos, err := parseArgs(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if len(pos) > 0 {
		_, _ = fmt.Fprintf(stderr, "%s: egress wireguard takes no positional arguments\n", brand.BinaryName)
		return ExitUsage
	}
	cfg, err := loadConfigFromEnv()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return ExitUsage
	}
	explicit := visitedFlags(fs)
	wgPath := cfg.WGConfigPath
	if explicit["wg-config"] {
		wgPath = strings.TrimSpace(*wgFlag)
	}
	if _, _, err := egress.LoadWireGuardConfigMode(wgPath); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: invalid wireguard config %s: %v\n", brand.BinaryName, wgPath, err)
		return ExitFailure
	}
	if err := config.SaveConfigKey(cfg.ConfigPath, "egress", string(config.EgressWireGuard)); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: save config: %v\n", brand.BinaryName, err)
		return ExitFailure
	}
	if explicit["wg-config"] {
		if err := config.SaveConfigKey(cfg.ConfigPath, "wg_config", wgPath); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: save config: %v\n", brand.BinaryName, err)
			return ExitFailure
		}
	}
	_, _ = fmt.Fprintf(stdout, "egress mode set to wireguard in %s (validated %s)\n", cfg.ConfigPath, wgPath)
	return ExitOK
}

type updateJSONResult struct {
	// Success is false only for an update that was refused, such as a package-manager install without --force.
	Success         *bool  `json:"success,omitempty"`
	Code            string `json:"code,omitempty"`
	Error           string `json:"error,omitempty"`
	Current         string `json:"current"`
	Latest          string `json:"latest,omitempty"`
	UpdateAvailable bool   `json:"updateAvailable"`
	Updated         bool   `json:"updated"`
	DryRun          bool   `json:"dryRun,omitempty"`
	ReleaseURL      string `json:"releaseUrl,omitempty"`
	ManagedBy       string `json:"managedBy,omitempty"`
	UpgradeHint     string `json:"upgradeHint,omitempty"`
}

func runUpdate(ctx context.Context, args []string, _ io.Reader, stdout, stderr io.Writer, rt Runtime) int {
	fs := flag.NewFlagSet(brand.BinaryName+" update", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		printSubcommandUsage(stderr, "update [--check] [--dry-run] [--version vX.Y.Z] [--force] [--json]", fs)
	}

	check := fs.Bool("check", false, "check if a newer release is available without installing")
	dryRun := fs.Bool("dry-run", false, "preview the update without modifying the executable")
	pinned := fs.String("version", "", "install a specific release tag, for example v0.1.0")
	force := fs.Bool("force", false, "allow replacing a package-manager-owned executable")
	asJSON := fs.Bool("json", false, "output JSON")
	cfgFlags := bindCommonConfigFlags(fs, false)

	pos, err := parseArgs(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if len(pos) > 0 {
		_, _ = fmt.Fprintf(stderr, "%s: update takes no positional arguments\n", brand.BinaryName)
		writeFailureJSON(stdout, *asJSON, serr.CodeInvalidRequest, "update takes no positional arguments")
		return ExitUsage
	}

	explicit := visitedFlags(fs)
	if explicit["version"] && (!strings.HasPrefix(*pinned, "v") || !update.IsReleaseVersion(*pinned)) {
		_, _ = fmt.Fprintf(stderr, "%s: --version must have the form vX.Y.Z, got %q\n", brand.BinaryName, *pinned)
		writeFailureJSON(stdout, *asJSON, serr.CodeInvalidRequest, fmt.Sprintf("--version must have the form vX.Y.Z, got %q", *pinned))
		return ExitUsage
	}
	if explicit["version"] && *check {
		_, _ = fmt.Fprintf(stderr, "%s: --check cannot be combined with --version\n", brand.BinaryName)
		writeFailureJSON(stdout, *asJSON, serr.CodeInvalidRequest, "--check cannot be combined with --version")
		return ExitUsage
	}

	cfg, err := cfgFlags.resolve(fs, true)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		errorFailureJSON(stdout, *asJSON, serr.CodeInternal, err)
		return ExitUsage
	}
	if rt == nil {
		_, _ = fmt.Fprintf(stderr, "%s: runtime is not configured\n", brand.BinaryName)
		writeFailureJSON(stdout, *asJSON, serr.CodeInternal, "runtime is not configured")
		return ExitFailure
	}
	doer, cleanup, err := rt.HTTPDoer(cfg)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		errorFailureJSON(stdout, *asJSON, serr.CodeInternal, err)
		return exitForError(ctx, err)
	}
	if cleanup != nil {
		defer cleanup()
	}

	client := &update.Client{
		HTTP:  doer,
		Force: *force,
	}
	current := version.Current().Version

	if !*check && !*dryRun {
		manager, hint, err := client.InstallOwner()
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
			errorFailureJSON(stdout, *asJSON, serr.CodeInternal, err)
			return ExitFailure
		}
		if manager != "" && !*force {
			if *asJSON {
				refused := false
				_ = writeJSON(stdout, updateJSONResult{
					Success:     &refused,
					Code:        string(serr.CodeInvalidRequest),
					Error:       fmt.Sprintf("%s was installed by %s; run: %s (or pass --force)", brand.BinaryName, manager, hint),
					Current:     current,
					ManagedBy:   manager,
					UpgradeHint: hint,
				})
			}
			_, _ = fmt.Fprintf(stderr, "%s was installed by %s; run: %s (or pass --force)\n", brand.BinaryName, manager, hint)
			return ExitFailure
		}
	}

	var rel *update.Release
	if explicit["version"] {
		rel, err = client.ByTag(ctx, *pinned)
	} else {
		rel, err = client.CheckLatest(ctx)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		errorFailureJSON(stdout, *asJSON, serr.CodeInternal, err)
		return exitForError(ctx, err)
	}

	cmp, isRel := update.CompareVersions(current, rel.Tag)
	newer := !isRel || cmp < 0
	if explicit["version"] {
		newer = current != rel.Tag
	}

	if *check || *dryRun {
		if *asJSON {
			if err := writeJSON(stdout, updateJSONResult{
				Current:         current,
				Latest:          rel.Tag,
				UpdateAvailable: newer,
				Updated:         false,
				DryRun:          *dryRun,
				ReleaseURL:      rel.PageURL,
			}); err != nil {
				_, _ = fmt.Fprintf(stderr, "%s: encode json: %v\n", brand.BinaryName, err)
				return ExitFailure
			}
			return ExitOK
		}
		if !newer {
			_, _ = fmt.Fprintf(stdout, "%s %s is up to date\n", brand.BinaryName, current)
			return ExitOK
		}
		if *dryRun {
			_, _ = fmt.Fprintf(stdout, "dry run: would update %s %s -> %s (%s)\n", brand.BinaryName, current, rel.Tag, rel.ArchiveURL)
		} else {
			_, _ = fmt.Fprintf(stdout, "update available: %s -> %s (%s)\n", current, rel.Tag, rel.PageURL)
		}
		return ExitOK
	}

	if !explicit["version"] && !update.IsReleaseVersion(current) {
		_, _ = fmt.Fprintf(stderr, "%s: build %s is not a release; pass --version vX.Y.Z to install a specific release\n", brand.BinaryName, current)
		writeFailureJSON(stdout, *asJSON, serr.CodeInvalidRequest, fmt.Sprintf("build %s is not a release; pass --version vX.Y.Z to install a specific release", current))
		return ExitUsage
	}
	if !newer {
		if *asJSON {
			_ = writeJSON(stdout, updateJSONResult{Current: current, Latest: rel.Tag})
		} else {
			_, _ = fmt.Fprintf(stdout, "%s %s is up to date\n", brand.BinaryName, current)
		}
		return ExitOK
	}

	if err := client.Apply(ctx, rel); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: update failed: %v\n", brand.BinaryName, err)
		errorFailureJSON(stdout, *asJSON, serr.CodeInternal, err)
		return exitForError(ctx, err)
	}

	// Best-effort refresh of update-check cache if present.
	if sp, spErr := updatecheck.SettingPath(); spErr == nil {
		if st, found, rErr := updatecheck.ReadState(sp); rErr == nil && found {
			st.LatestVersion = rel.Tag
			_ = updatecheck.WriteState(sp, st)
		}
	}

	if *asJSON {
		if err := writeJSON(stdout, updateJSONResult{
			Current:         current,
			Latest:          rel.Tag,
			UpdateAvailable: true,
			Updated:         true,
			ReleaseURL:      rel.PageURL,
		}); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: encode json: %v\n", brand.BinaryName, err)
			return ExitFailure
		}
		return ExitOK
	}
	_, _ = fmt.Fprintf(stdout, "updated %s %s -> %s\n", brand.BinaryName, current, rel.Tag)
	return ExitOK
}
