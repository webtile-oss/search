package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/webtile-oss/search/internal/brand"
	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/setup"
	"github.com/webtile-oss/search/internal/version"
)

type doctorHost struct {
	userConfigDir func() (string, error)
	lookPath      func(string) (string, error)
	setupEnv      func() setup.Env
	loadConfig    func() (config.Config, error)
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
}

type doctorReport struct {
	OK          bool                  `json:"ok"`
	Version     version.Info          `json:"version"`
	Config      doctorConfigInfo      `json:"config"`
	Credentials doctorCredentialsInfo `json:"credentials"`
	Egress      doctorEgressInfo      `json:"egress"`
	Siblings    doctorSiblingsInfo    `json:"siblings"`
	Harnesses   []setup.HarnessStatus `json:"harnesses"`
	Hints       []string              `json:"hints,omitempty"`
}

func runDoctor(ctx context.Context, args []string, _ io.Reader, stdout, stderr io.Writer, rt Runtime) int {
	return executeDoctor(ctx, args, defaultDoctorHost(), stdout, stderr, rt)
}

func executeDoctor(ctx context.Context, args []string, host doctorHost, stdout, stderr io.Writer, rt Runtime) int {
	fs := flag.NewFlagSet(brand.BinaryName+" doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { printSubcommandUsage(stderr, "doctor [--json]", fs) }
	asJSON := fs.Bool("json", false, "output structured JSON report")

	pos, err := parseArgs(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if len(pos) > 0 {
		_, _ = fmt.Fprintf(stderr, "%s: doctor takes no positional arguments\n", brand.BinaryName)
		return ExitUsage
	}

	report := buildDoctorReport(ctx, host, rt)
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
	} else if valErr := cfg.Validate(); valErr != nil {
		report.OK = false
		report.Config = doctorConfigInfo{
			Valid:   false,
			Error:   valErr.Error(),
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
		dupPaths = scanDuplicateWGKeys(cfgBase)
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
	}

	if host.setupEnv != nil {
		report.Harnesses = setup.CheckHarnesses(ctx, host.setupEnv())
	} else {
		report.Harnesses = []setup.HarnessStatus{}
	}

	// D1 free-only expansion hints (NEVER paid API hints!).
	if cfg.Credentials.SearXNGURL == "" {
		report.Hints = append(report.Hints, "Optional free web expansion: point WEBTILE_SEARCH_SEARXNG_URL at your local or LAN SearXNG instance.")
	}
	if cfg.Credentials.MarginaliaAPIKey == "" && !cfg.MarginaliaPublic {
		report.Hints = append(report.Hints, "Optional free independent web index: set a free Marginalia key in WEBTILE_SEARCH_MARGINALIA_API_KEY (or opt into WEBTILE_SEARCH_MARGINALIA_PUBLIC=1).")
	}

	return report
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

// scanDuplicateWGKeys compares hashed PrivateKey/PublicKey fingerprints across <cfg>/webtile/*/wg.conf
// without ever returning or printing key material (M7).
func scanDuplicateWGKeys(configBaseDir string) []string {
	pattern := filepath.Join(configBaseDir, brand.BrandSlug, "*", "wg.conf")
	matches, err := filepath.Glob(pattern)
	if err != nil || len(matches) < 2 {
		return nil
	}
	byFingerprint := make(map[string][]string)
	for _, p := range matches {
		info, err := os.Lstat(p)
		if err != nil || info.Mode()&fs.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() > 64*1024 {
			continue
		}
		raw, err := os.ReadFile(p) //nolint:gosec // Validated regular wg.conf inside user config dir.
		if err != nil {
			continue
		}
		for line := range strings.SplitSeq(string(raw), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "[") {
				continue
			}
			k, v, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			keyName := strings.ToLower(strings.TrimSpace(k))
			val := strings.TrimSpace(v)
			if (keyName == "privatekey" || keyName == "publickey") && val != "" && !strings.HasPrefix(val, "<") {
				sum := sha256.Sum256([]byte(keyName + ":" + val))
				fp := hex.EncodeToString(sum[:16])
				byFingerprint[fp] = append(byFingerprint[fp], p)
			}
		}
	}
	seen := make(map[string]bool)
	var dup []string
	for _, paths := range byFingerprint {
		if len(paths) < 2 {
			continue
		}
		for _, p := range paths {
			if !seen[p] {
				seen[p] = true
				dup = append(dup, p)
			}
		}
	}
	sort.Strings(dup)
	return dup
}

func printDoctorText(w io.Writer, r doctorReport) {
	_, _ = fmt.Fprintf(w, "OK version: %s (%s, %s, %s)\n", r.Version.Version, r.Version.Commit, r.Version.GoVersion, r.Version.Platform)
	if r.Config.Valid {
		_, _ = fmt.Fprintf(w, "OK config: valid (egress=%s, tls-profile=%s, cache-mb=%d)\n", r.Config.Egress, r.Config.TLS, r.Config.CacheMB)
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

	_, _ = fmt.Fprintf(w, "OK siblings: webtile-scrape=%t webtile-focus=%t\n", r.Siblings.ScrapeFound, r.Siblings.FocusFound)
	for _, h := range r.Harnesses {
		tag := "OK"
		if h.Err != nil {
			tag = "WARN"
		}
		_, _ = fmt.Fprintf(w, "%s harness/%s: %s\n", tag, h.Name, h.Detail)
	}
	for _, hint := range r.Hints {
		_, _ = fmt.Fprintf(w, "HINT: %s\n", hint)
	}
}
