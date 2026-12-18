package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/webtile-oss/search/internal/brand"
	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/daemon"
	"github.com/webtile-oss/search/internal/egress"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/harnesscan"
	"github.com/webtile-oss/search/internal/netutil"
	"github.com/webtile-oss/search/internal/serr"
	"github.com/webtile-oss/search/internal/setup"
	"github.com/webtile-oss/search/internal/version"
)

type doctorHost struct {
	userConfigDir func() (string, error)
	lookPath      func(string) (string, error)
	setupEnv      func() setup.Env
	loadConfig    func() (config.Config, error)
	resolver      netutil.Resolver
}

func defaultDoctorHost() doctorHost {
	return doctorHost{
		userConfigDir: os.UserConfigDir,
		lookPath:      exec.LookPath,
		setupEnv:      setupEnvFactory,
		loadConfig:    config.LoadFromEnv,
	}
}

type doctorConfigInfo struct {
	Valid   bool   `json:"valid"`
	Error   string `json:"error,omitempty"`
	Warning string `json:"warning,omitempty"`
	Egress  string `json:"egress"`
	TLS     string `json:"tlsProfile"`
	CacheMB int    `json:"cacheMb"`
}

type doctorCredentialsInfo struct {
	Path    string            `json:"path"`
	Exists  bool              `json:"exists"`
	Mode    string            `json:"mode,omitempty"`
	ModeOK  bool              `json:"modeOk"`
	Keys    []string          `json:"keys"`
	Sources map[string]string `json:"sources,omitempty"`
	Error   string            `json:"error,omitempty"`
}

type doctorEgressInfo struct {
	Mode              string   `json:"mode"`
	Healthy           bool     `json:"healthy"`
	Detail            string   `json:"detail,omitempty"`
	DuplicateKeyPaths []string `json:"duplicateKeyPaths,omitempty"`
	DuplicateWarning  string   `json:"duplicateWarning,omitempty"`
}

type doctorSiblingsInfo struct {
	ScrapeFound bool   `json:"scrapeFound"`
	ScrapePath  string `json:"scrapePath,omitempty"`
	FocusFound  bool   `json:"focusFound"`
	FocusPath   string `json:"focusPath,omitempty"`
	TrackFound  bool   `json:"trackFound"`
	TrackPath   string `json:"trackPath,omitempty"`
}

type doctorSearXNGInfo struct {
	Configured bool     `json:"configured"`
	Host       string   `json:"host,omitempty"`
	PinnedIPs  []string `json:"pinnedIps,omitempty"`
	Error      string   `json:"error,omitempty"`
}

// doctorDaemonInfo describes the running shared daemon. Doctor never starts or stops it for this check.
type doctorDaemonInfo struct {
	Checked    bool   `json:"checked"`
	Running    bool   `json:"running"`
	Version    string `json:"version,omitempty"`
	Compatible bool   `json:"compatible"`
	Endpoint   string `json:"endpoint,omitempty"`
	Problem    string `json:"problem,omitempty"`
	Warning    string `json:"warning,omitempty"`
	Action     string `json:"action,omitempty"`
	Error      string `json:"error,omitempty"`
	// Replaced is the version of an outdated daemon that the MCP check replaced.
	Replaced string `json:"replaced,omitempty"`
}

// doctorMCPInfo is the result of starting "<binary> mcp" the way a harness does.
type doctorMCPInfo struct {
	Checked bool   `json:"checked"`
	OK      bool   `json:"ok"`
	Tools   int    `json:"tools,omitempty"`
	Error   string `json:"error,omitempty"`
	Skipped string `json:"skipped,omitempty"`
}

type doctorEngineCooldown struct {
	Engine              string `json:"engine"`
	Tier                string `json:"tier"`
	CircuitState        string `json:"circuitState"`
	CooldownRemainingMs int64  `json:"cooldownRemainingMs,omitempty"`
}

type daemonEngineInspector interface {
	DaemonEngines(ctx context.Context, cfg config.Config) (engine.EnginesResult, error)
}

type doctorReport struct {
	OK              bool                   `json:"ok"`
	Version         version.Info           `json:"version"`
	Daemon          doctorDaemonInfo       `json:"daemon"`
	MCP             doctorMCPInfo          `json:"mcp"`
	Config          doctorConfigInfo       `json:"config"`
	Credentials     doctorCredentialsInfo  `json:"credentials"`
	Egress          doctorEgressInfo       `json:"egress"`
	SearXNG         *doctorSearXNGInfo     `json:"searxng,omitempty"`
	EngineCooldowns []doctorEngineCooldown `json:"engineCooldowns,omitempty"`
	Siblings        doctorSiblingsInfo     `json:"siblings"`
	Harnesses       []setup.HarnessStatus  `json:"harnesses"`
	// Scan is what the read-only harness scan found. It reads configuration files only: it starts no tool, no MCP server and
	// no daemon, and it never reads a secret.
	Scan  *harnesscan.Result `json:"scan,omitempty"`
	Hints []string           `json:"hints,omitempty"`
}

func runDoctor(ctx context.Context, args []string, _ io.Reader, stdout, stderr io.Writer, rt Runtime) int {
	return executeDoctor(ctx, args, defaultDoctorHost(), stdout, stderr, rt)
}

func executeDoctor(ctx context.Context, args []string, host doctorHost, stdout, stderr io.Writer, rt Runtime) int {
	fs := flag.NewFlagSet(brand.BinaryName+" doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { printSubcommandUsage(stderr, "doctor [--json] [--skip-mcp]", fs) }
	asJSON := fs.Bool("json", false, "output structured JSON report")
	skipMCP := fs.Bool("skip-mcp", false, "do not start \""+brand.BinaryName+" mcp\" to check that it serves tools (that check can start or replace the daemon)")

	pos, err := parseArgs(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if len(pos) > 0 {
		_, _ = fmt.Fprintf(stderr, "%s: doctor takes no positional arguments\n", brand.BinaryName)
		writeFailureJSON(stdout, *asJSON, serr.CodeInvalidRequest, "doctor takes no positional arguments")
		return ExitUsage
	}

	report := buildDoctorReport(ctx, host, rt)
	// The daemon is inspected before anything else touches the agent tools' configuration, and --skip-mcp is honoured
	// before any check that could start a program.
	checkDoctorDaemon(ctx, host, rt, *skipMCP, &report)
	fillDoctorHarnesses(host, &report)
	if *asJSON {
		if err := writeJSON(stdout, report); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: encode json: %v\n", brand.BinaryName, err)
			return ExitFailure
		}
	} else {
		printDoctorText(stdout, report)
	}
	if !report.OK {
		return ExitFailure
	}
	return ExitOK
}

func buildDoctorReport(ctx context.Context, host doctorHost, rt Runtime) doctorReport {
	report := doctorReport{
		OK:      true,
		Version: version.Current(),
	}

	loader := host.loadConfig
	if loader == nil {
		loader = config.LoadFromEnv
	}
	cfg, loadErr := loader()
	if loadErr != nil {
		report.OK = false
		report.Config = doctorConfigInfo{Valid: false, Error: loadErr.Error()}
	} else if baseErr := cfg.ValidateBase(); baseErr != nil {
		report.OK = false
		report.Config = doctorConfigInfo{
			Valid:   false,
			Error:   baseErr.Error(),
			Egress:  string(cfg.Egress),
			TLS:     string(cfg.TLSProfile),
			CacheMB: cfg.CacheMB,
		}
	} else {
		report.Config = doctorConfigInfo{
			Valid:   true,
			Egress:  string(cfg.Egress),
			TLS:     string(cfg.TLSProfile),
			CacheMB: cfg.CacheMB,
		}
		if listenerErr := cfg.ValidateListener(); listenerErr != nil {
			if config.IsLoopbackListen(cfg.ListenAddr) && cfg.Credentials.HasPaidBYOK() && cfg.AuthToken == "" {
				report.Config.Warning = "TCP serve requires --auth-token when paid BYOK keys are configured; Unix socket mode (--listen off) is unaffected"
			} else {
				report.OK = false
				report.Config.Valid = false
				report.Config.Error = listenerErr.Error()
			}
		}
		if socketErr := cfg.ValidateSocket(); socketErr != nil {
			report.OK = false
			report.Config.Valid = false
			report.Config.Error = socketErr.Error()
		}
	}

	// Credentials inspection: key names + provenance ONLY, NEVER values!
	credInfo := doctorCredentialsInfo{
		Path:    cfg.CredentialsPath,
		Keys:    cfg.Credentials.ConfiguredCredentialNames(),
		Sources: filterNonEmptySources(cfg.Credentials.Sources),
		ModeOK:  true,
	}
	if credInfo.Keys == nil {
		credInfo.Keys = []string{}
	}
	if cfg.CredentialsPath != "" {
		if st, err := os.Lstat(cfg.CredentialsPath); err == nil {
			credInfo.Exists = true
			credInfo.Mode = fmt.Sprintf("%04o", st.Mode().Perm())
			if st.Mode()&os.ModeSymlink != 0 {
				credInfo.ModeOK = false
				credInfo.Error = "credentials file must not be a symlink"
				report.OK = false
			} else if runtime.GOOS != "windows" && st.Mode().Perm()&0o077 != 0 {
				credInfo.ModeOK = false
				credInfo.Error = fmt.Sprintf("mode %s is too permissive (must be 0600)", credInfo.Mode)
				report.OK = false
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			credInfo.ModeOK = false
			credInfo.Error = err.Error()
			report.OK = false
		}
	}
	report.Credentials = credInfo

	// Egress status & M7 duplicate WireGuard key detection across <cfg>/webtile/*/wg.conf.
	var egressSt engine.EgressStatus
	if rt != nil {
		if st, err := rt.EgressStatus(ctx, cfg); err == nil {
			egressSt = st
		} else {
			egressSt = engine.EgressStatus{Mode: string(cfg.Egress), Healthy: false, Detail: err.Error()}
		}
	} else {
		egressSt = engine.EgressStatus{Mode: string(cfg.Egress), Healthy: cfg.Egress == config.EgressDirect}
	}

	cfgBase := ""
	if host.userConfigDir != nil {
		if dir, err := host.userConfigDir(); err == nil {
			cfgBase = dir
		}
	}
	var dupPaths []string
	if rt != nil && cfgBase != "" {
		if paths, err := rt.DuplicateWGKeys(cfgBase); err == nil {
			dupPaths = paths
		}
	}
	if len(dupPaths) == 0 && len(egressSt.DuplicateKeyPaths) > 0 {
		dupPaths = egressSt.DuplicateKeyPaths
	}
	if len(dupPaths) == 0 && cfgBase != "" {
		if paths, err := egress.CheckDuplicateWGKeys(cfgBase); err == nil {
			dupPaths = paths
		}
	}
	sort.Strings(dupPaths)
	report.Egress = doctorEgressInfo{
		Mode:              egressSt.Mode,
		Healthy:           egressSt.Healthy,
		Detail:            egressSt.Detail,
		DuplicateKeyPaths: dupPaths,
	}
	if len(dupPaths) > 0 {
		report.Egress.DuplicateWarning = fmt.Sprintf(
			"duplicate WireGuard keypair shared across %s; give each Webtile tool its own keypair",
			strings.Join(dupPaths, ", "),
		)
	}
	if !report.Egress.Healthy && cfg.Egress == config.EgressWireGuard {
		report.OK = false
	}

	if searxURLs := cfg.Credentials.EffectiveSearXNGURLs(); len(searxURLs) > 0 {
		report.SearXNG = inspectDoctorSearXNG(ctx, searxURLs[0], cfg.Egress, host.resolver)
	}

	// Read-only PATH detection for sibling Webtile tools.
	if host.lookPath != nil {
		if p, err := host.lookPath(brand.ProductScrape.Binary); err == nil {
			report.Siblings.ScrapeFound = true
			report.Siblings.ScrapePath = p
		}
		if p, err := host.lookPath(brand.ProductFocus.Binary); err == nil {
			report.Siblings.FocusFound = true
			report.Siblings.FocusPath = p
		}
		if p, err := host.lookPath(brand.ProductTrack.Binary); err == nil {
			report.Siblings.TrackFound = true
			report.Siblings.TrackPath = p
		}
	}

	report.Harnesses = []setup.HarnessStatus{}

	// D1 free-only expansion hints (NEVER paid API hints!).
	if len(cfg.Credentials.EffectiveSearXNGURLs()) == 0 {
		report.Hints = append(report.Hints, `Optional free web expansion: run "webtile-search searxng init" and point WEBTILE_SEARCH_SEARXNG_URL at your local or LAN SearXNG instance.`)
	}
	if cfg.Credentials.MarginaliaAPIKey == "" && !cfg.MarginaliaPublic {
		report.Hints = append(report.Hints, "Optional free independent web index: set a free Marginalia key in WEBTILE_SEARCH_MARGINALIA_API_KEY (or opt into WEBTILE_SEARCH_MARGINALIA_PUBLIC=1).")
	}

	return report
}

// fillDoctorHarnesses reads the configuration of the agent tools into report. A registered entry that cannot start the
// server fails the check; the other findings are warnings.
func fillDoctorHarnesses(host doctorHost, report *doctorReport) {
	if host.setupEnv == nil {
		return
	}
	scan, statuses := setup.InspectHarnesses(host.setupEnv())
	report.Scan = &scan
	report.Harnesses = statuses
	for _, h := range statuses {
		if h.Broken {
			report.OK = false
		}
	}
}

// checkDoctorDaemon inspects the running daemon first, without side effects, and then starts
// "<binary> mcp" as a harness would. Runtimes that cannot control the daemon skip both checks.
func checkDoctorDaemon(ctx context.Context, host doctorHost, rt Runtime, skipMCP bool, report *doctorReport) {
	dc, ok := rt.(DaemonController)
	if !ok {
		report.MCP.Skipped = "runtime cannot start the MCP server"
		return
	}
	loader := host.loadConfig
	if loader == nil {
		loader = config.LoadFromEnv
	}
	cfg, cfgErr := loader()
	daemonBad := false
	if cfgErr == nil {
		report.Daemon.Checked = true
		daemonBad = fillDoctorDaemon(ctx, dc, cfg, &report.Daemon)
	}
	if skipMCP {
		report.MCP.Skipped = "--skip-mcp"
	} else {
		report.MCP.Checked = true
		tools, err := dc.CheckMCP(ctx)
		report.MCP.Tools = tools
		if err != nil {
			report.MCP.Error = err.Error()
			report.OK = false
		} else {
			report.MCP.OK = true
			// Starting "mcp" replaces an outdated daemon; report the state it left behind.
			if daemonBad && report.Daemon.Error == "" {
				before := report.Daemon.Version
				report.Daemon = doctorDaemonInfo{Checked: true}
				daemonBad = fillDoctorDaemon(ctx, dc, cfg, &report.Daemon)
				if !daemonBad && report.Daemon.Running && report.Daemon.Version != before {
					report.Daemon.Replaced = before
				}
			}
		}
	}
	if daemonBad {
		report.OK = false
	}
	if cfgErr == nil && report.Daemon.Running && report.Daemon.Compatible {
		fillDoctorCooldowns(ctx, rt, cfg, report)
	}
}

func fillDoctorCooldowns(ctx context.Context, rt Runtime, cfg config.Config, report *doctorReport) {
	insp, ok := rt.(daemonEngineInspector)
	if !ok {
		return
	}
	engRes, err := insp.DaemonEngines(ctx, cfg)
	if err != nil {
		return
	}
	var cooldowns []doctorEngineCooldown
	ddgCooled := false
	for _, e := range engRes.Engines {
		isOpen := e.CircuitState != "" && !strings.EqualFold(e.CircuitState, "closed")
		if !isOpen && e.CooldownRemainingMs <= 0 {
			continue
		}
		cooldowns = append(cooldowns, doctorEngineCooldown{
			Engine:              e.ID,
			Tier:                string(e.Tier),
			CircuitState:        e.CircuitState,
			CooldownRemainingMs: e.CooldownRemainingMs,
		})
		if strings.EqualFold(e.ID, "ddg") {
			ddgCooled = true
		}
	}
	sort.Slice(cooldowns, func(i, j int) bool {
		return cooldowns[i].Engine < cooldowns[j].Engine
	})
	report.EngineCooldowns = cooldowns
	if ddgCooled && len(cfg.Credentials.EffectiveSearXNGURLs()) == 0 {
		// Surface the actionable DDG cooldown -> self-hosted SearXNG hint first (D1 free-only).
		filtered := make([]string, 0, len(report.Hints)+1)
		filtered = append(filtered, ddgSearXNGHint)
		for _, h := range report.Hints {
			if strings.Contains(h, "WEBTILE_SEARCH_SEARXNG_URL") {
				continue
			}
			filtered = append(filtered, h)
		}
		report.Hints = filtered
	}
}

// fillDoctorDaemon records the daemon status in info and reports whether it is a problem.
func fillDoctorDaemon(ctx context.Context, dc DaemonController, cfg config.Config, info *doctorDaemonInfo) bool {
	st, err := dc.DaemonStatus(ctx, cfg)
	info.Running = st.Running
	info.Version = st.Version
	info.Compatible = st.Compatible
	info.Endpoint = st.Endpoint
	info.Problem = st.Problem
	info.Warning = st.Warning
	info.Action = string(st.Action)
	if err != nil {
		info.Error = err.Error()
		return true
	}
	// An outdated auto-started daemon is a problem until something replaces it; a daemon that is kept
	// (started explicitly, or newer) is only a warning.
	return st.Running && (!st.Compatible || st.Action == daemon.ActionReplace)
}

func filterNonEmptySources(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]string, len(src))
	for k, v := range src {
		if v != "" {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func inspectDoctorSearXNG(ctx context.Context, rawURL string, egressMode config.EgressMode, resolver netutil.Resolver) *doctorSearXNGInfo {
	info := &doctorSearXNGInfo{Configured: true}
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" || u.User != nil {
		info.Error = "invalid SearXNG URL"
		return info
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		info.Error = "SearXNG URL scheme must be http or https"
		return info
	}
	hostname := strings.ToLower(u.Hostname())
	info.Host = hostname
	if egressMode == config.EgressWireGuard {
		if _, err := netip.ParseAddr(hostname); err != nil {
			info.PinnedIPs = []string{"deferred (resolved via WireGuard tunnel at runtime)"}
			return info
		}
	}
	resolveCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	hp, err := netutil.NewHostPinnedDialer(resolveCtx, u.Hostname(), resolver, nil)
	if err != nil {
		info.Error = err.Error()
		return info
	}
	info.Host = hp.Host()
	ips := hp.PinnedIPs()
	info.PinnedIPs = make([]string, len(ips))
	for i, ip := range ips {
		info.PinnedIPs[i] = ip.String()
	}
	return info
}

func printDoctorDaemonText(w io.Writer, r doctorReport) {
	d := r.Daemon
	switch {
	case !d.Checked:
	case d.Error != "":
		_, _ = fmt.Fprintf(w, "FAIL daemon: %s\n", d.Error)
	case !d.Running:
		_, _ = fmt.Fprintf(w, "OK daemon: not running (starts on first use at %s)\n", d.Endpoint)
	case !d.Compatible:
		_, _ = fmt.Fprintf(w, "FAIL daemon: running version %s at %s: %s; run %q\n", d.Version, d.Endpoint, d.Problem, brand.BinaryName+" daemon stop")
	case d.Action == string(daemon.ActionReplace):
		_, _ = fmt.Fprintf(w, "FAIL daemon: %s (%s)\n", d.Warning, d.Endpoint)
	case d.Warning != "":
		_, _ = fmt.Fprintf(w, "WARN daemon: %s (%s)\n", d.Warning, d.Endpoint)
	case d.Replaced != "":
		_, _ = fmt.Fprintf(w, "OK daemon: replaced outdated version %s; now running version %s at %s\n", d.Replaced, d.Version, d.Endpoint)
	default:
		_, _ = fmt.Fprintf(w, "OK daemon: running version %s at %s\n", d.Version, d.Endpoint)
	}
	m := r.MCP
	switch {
	case m.Skipped != "":
		_, _ = fmt.Fprintf(w, "SKIP mcp: %s\n", m.Skipped)
	case m.OK:
		_, _ = fmt.Fprintf(w, "OK mcp: \"%s mcp\" started and served %d tools\n", brand.BinaryName, m.Tools)
	case m.Checked:
		_, _ = fmt.Fprintf(w, "FAIL mcp: \"%s mcp\" did not serve tools: %s\n", brand.BinaryName, m.Error)
	}
}

func printDoctorText(w io.Writer, r doctorReport) {
	_, _ = fmt.Fprintf(w, "OK version: %s (%s, %s, %s)\n", r.Version.Version, r.Version.Commit, r.Version.GoVersion, r.Version.Platform)
	printDoctorDaemonText(w, r)
	if r.Config.Valid {
		_, _ = fmt.Fprintf(w, "OK config: valid (egress=%s, tls-profile=%s, cache-mb=%d)\n", r.Config.Egress, r.Config.TLS, r.Config.CacheMB)
		if r.Config.Warning != "" {
			_, _ = fmt.Fprintf(w, "WARN config: %s\n", r.Config.Warning)
		}
	} else {
		_, _ = fmt.Fprintf(w, "FAIL config: %s\n", r.Config.Error)
	}

	credKeys := "none"
	if len(r.Credentials.Keys) > 0 {
		parts := make([]string, len(r.Credentials.Keys))
		for i, k := range r.Credentials.Keys {
			src := r.Credentials.Sources[k]
			if src != "" {
				parts[i] = k + "(" + src + ")"
			} else {
				parts[i] = k
			}
		}
		credKeys = strings.Join(parts, ", ")
	}
	if r.Credentials.Error != "" {
		_, _ = fmt.Fprintf(w, "FAIL credentials: %s (%s; keys=%s)\n", r.Credentials.Path, r.Credentials.Error, credKeys)
	} else if r.Credentials.Exists {
		_, _ = fmt.Fprintf(w, "OK credentials: %s (mode=%s; keys=%s)\n", r.Credentials.Path, r.Credentials.Mode, credKeys)
	} else {
		_, _ = fmt.Fprintf(w, "OK credentials: %s (not present; keys=%s)\n", r.Credentials.Path, credKeys)
	}

	egTag := "OK"
	if !r.Egress.Healthy {
		egTag = "WARN"
	}
	_, _ = fmt.Fprintf(w, "%s egress: mode=%s healthy=%t", egTag, r.Egress.Mode, r.Egress.Healthy)
	if r.Egress.Detail != "" {
		_, _ = fmt.Fprintf(w, " (%s)", r.Egress.Detail)
	}
	_, _ = fmt.Fprintln(w)
	if r.Egress.DuplicateWarning != "" {
		_, _ = fmt.Fprintf(w, "WARN wireguard: %s\n", r.Egress.DuplicateWarning)
	}
	if r.SearXNG != nil && r.SearXNG.Configured {
		if r.SearXNG.Error != "" {
			_, _ = fmt.Fprintf(w, "WARN searxng: host=%s (%s)\n", r.SearXNG.Host, r.SearXNG.Error)
		} else {
			_, _ = fmt.Fprintf(w, "OK searxng: host=%s pinned_ips=%s\n", r.SearXNG.Host, strings.Join(r.SearXNG.PinnedIPs, ", "))
		}
	}
	if len(r.EngineCooldowns) > 0 {
		parts := make([]string, len(r.EngineCooldowns))
		for i, c := range r.EngineCooldowns {
			if c.CooldownRemainingMs > 0 {
				parts[i] = fmt.Sprintf("%s=%s(%s)", c.Engine, c.CircuitState, formatCooldownMs(c.CooldownRemainingMs))
			} else {
				parts[i] = fmt.Sprintf("%s=%s", c.Engine, c.CircuitState)
			}
		}
		_, _ = fmt.Fprintf(w, "WARN cooldowns: %s\n", strings.Join(parts, ", "))
	}

	_, _ = fmt.Fprintf(w, "OK siblings: webtile-scrape=%t webtile-focus=%t webtile-track=%t\n", r.Siblings.ScrapeFound, r.Siblings.FocusFound, r.Siblings.TrackFound)
	for _, h := range r.Harnesses {
		tag := "OK"
		switch {
		case h.Broken:
			tag = "FAIL"
		case h.Err != nil:
			tag = "WARN"
		}
		_, _ = fmt.Fprintf(w, "%s harness/%s: %s\n", tag, h.Name, h.Detail)
		for _, f := range h.Findings {
			findingTag := "WARN"
			if f.Severity == harnesscan.SeverityError {
				findingTag = "FAIL"
			}
			_, _ = fmt.Fprintf(w, "%s harness/%s: %s\n", findingTag, h.Name, f.Message)
		}
	}
	for _, hint := range r.Hints {
		_, _ = fmt.Fprintf(w, "HINT: %s\n", hint)
	}
}
