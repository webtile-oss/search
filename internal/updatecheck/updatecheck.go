// Package updatecheck runs the daily check for newer webtile-search releases and newly published
// sibling Webtile products. It is on by default (owner decision 2026-12-19, replacing D6) and only
// notifies: nothing is installed without the user's consent. WEBTILE_SEARCH_UPDATE_CHECK=off or
// setup --update-check=off turns it off, and then it makes zero network calls.
package updatecheck

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/webtile-oss/search/internal/brand"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/update"
)

// EnvVar overrides the persisted update-check mode ("on" or "off").
const EnvVar = "WEBTILE_SEARCH_UPDATE_CHECK"

// Effective modes and source labels.
const (
	ModeOff = "off"
	ModeOn  = "on"

	SourceFile    = "setting file"
	SourceDefault = "default"
)

// Interval is the minimum duration between outbound release/catalog checks.
const Interval = 24 * time.Hour

// CheckTimeout bounds each outbound HTTP check (D8: 3s timeout, zero PII).
const CheckTimeout = 3 * time.Second

const (
	stateFileName   = "update-check.json"
	stateFileMode   = fs.FileMode(0o600)
	maxStateBytes   = 256 << 10
	maxResponseSize = 1 << 20
	defaultAPIBase  = "https://api.github.com"
)

var (
	githubAllowedHosts   = []string{"github.com", "api.github.com"}
	productsAllowedHosts = []string{"webtile.sh"}
)

// StateFile is the JSON document persisted at <userConfigDir>/webtile/search/update-check.json. Mode is
// "on" or "off" when the user chose one with setup --update-check, and empty when nobody chose: the
// default applies then, and the daily check only records its result in the file.
type StateFile struct {
	Mode          string    `json:"mode,omitempty"`
	LastChecked   time.Time `json:"last_checked,omitempty"`
	LatestVersion string    `json:"latest_version,omitempty"`
	SeenProducts  []string  `json:"seen_products,omitempty"`
	// ModeVersion 2 marks a mode chosen with 0.1.5 or later. Installers before 0.1.5 wrote mode "off" for every
	// user; that legacy "off" is ignored once (the default, on, applies) so those users see update notices. A user
	// who turns the check off again writes ModeVersion 2, which is honored.
	ModeVersion int `json:"mode_version,omitempty"`
}

// modeVersion is the ModeVersion written by SetMode.
const modeVersion = 2

// SettingPath returns <userConfigDir>/webtile/search/update-check.json.
func SettingPath() (string, error) {
	cfgDir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("locate user config directory: %w", err)
	}
	return SettingPathIn(cfgDir), nil
}

// SettingPathIn returns <configDir>/webtile/search/update-check.json.
func SettingPathIn(configDir string) string {
	if strings.TrimSpace(configDir) == "" {
		return ""
	}
	return brand.DirPath(configDir, stateFileName)
}

// ResolveMode returns the effective mode ("on" or "off") and its provenance.
func ResolveMode(envValue, statePath string) (mode, source string, err error) {
	v := strings.ToLower(strings.TrimSpace(envValue))
	switch v {
	case "":
	case ModeOn, ModeOff:
		return v, EnvVar, nil
	default:
		return ModeOff, SourceDefault, fmt.Errorf("%s must be on or off, got %q", EnvVar, envValue)
	}
	st, found, err := ReadState(statePath)
	if err != nil {
		return ModeOff, SourceDefault, err
	}
	if !found || st.Mode == "" || (st.Mode == ModeOff && st.ModeVersion < modeVersion) {
		return ModeOn, SourceDefault, nil
	}
	return st.Mode, SourceFile, nil
}

// ReadState reads statePath, refusing symlinks, non-regular files, and malformed JSON.
func ReadState(statePath string) (st StateFile, found bool, err error) {
	if strings.TrimSpace(statePath) == "" {
		return StateFile{Mode: ModeOff}, false, nil
	}
	info, err := os.Lstat(statePath)
	if errors.Is(err, fs.ErrNotExist) {
		return StateFile{Mode: ModeOff}, false, nil
	}
	if err != nil {
		return StateFile{Mode: ModeOff}, false, fmt.Errorf("stat update check state %s: %w", statePath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return StateFile{Mode: ModeOff}, false, fmt.Errorf("refusing symlink update check state %s", statePath)
	}
	if !info.Mode().IsRegular() {
		return StateFile{Mode: ModeOff}, false, fmt.Errorf("refusing non-regular update check state %s", statePath)
	}
	if info.Size() > maxStateBytes {
		return StateFile{Mode: ModeOff}, false, fmt.Errorf("update check state %s exceeds %d bytes", statePath, maxStateBytes)
	}
	data, err := os.ReadFile(statePath) //nolint:gosec // Validated regular non-symlink path.
	if err != nil {
		return StateFile{Mode: ModeOff}, false, fmt.Errorf("read update check state %s: %w", statePath, err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&st); err != nil {
		return StateFile{Mode: ModeOff}, false, fmt.Errorf("decode update check state %s: %w", statePath, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return StateFile{Mode: ModeOff}, false, fmt.Errorf("update check state %s has trailing data", statePath)
	}
	switch st.Mode {
	case ModeOn, ModeOff, "":
	default:
		return StateFile{Mode: ModeOff}, false, fmt.Errorf("update check state %s has invalid mode %q", statePath, st.Mode)
	}
	return st, true, nil
}

// WriteState atomically writes st to statePath with 0600 permissions, refusing symlink targets.
func WriteState(statePath string, st StateFile) error {
	if strings.TrimSpace(statePath) == "" {
		return errors.New("update check state path is empty")
	}
	if st.Mode != ModeOn && st.Mode != ModeOff && st.Mode != "" {
		return fmt.Errorf("invalid update check mode %q", st.Mode)
	}
	if info, err := os.Lstat(statePath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink update check state %s", statePath)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("refusing non-regular update check state %s", statePath)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("encode update check state: %w", err)
	}
	return writeFileAtomic(statePath, append(data, '\n'), stateFileMode)
}

// SetMode updates only the mode field of statePath, preserving last_checked, latest_version, and seen_products.
func SetMode(statePath, mode string) error {
	if mode != ModeOn && mode != ModeOff {
		return fmt.Errorf("invalid update check mode %q", mode)
	}
	st, found, err := ReadState(statePath)
	if err != nil || !found {
		st = StateFile{Mode: mode}
	} else {
		st.Mode = mode
	}
	st.ModeVersion = modeVersion
	return WriteState(statePath, st)
}

// RemoveState deletes statePath if present, refusing symlinks.
func RemoveState(statePath string) (removed bool, err error) {
	if strings.TrimSpace(statePath) == "" {
		return false, nil
	}
	info, err := os.Lstat(statePath)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat update check state %s: %w", statePath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("refusing to remove symlink %s", statePath)
	}
	if err := os.Remove(statePath); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("remove update check state %s: %w", statePath, err)
	}
	return true, nil
}

// Options configures a Notifier implementing engine.UpdateNoticeProvider.
type Options struct {
	StatePath      string
	EnvValue       string
	CurrentVersion string
	HTTP           engine.HTTPDoer
	ExePath        string
	Repo           string
	APIBaseURL     string
	ProductsURL    string
	Logger         *slog.Logger
	Now            func() time.Time
}

// Notifier performs opt-in daily release and sibling-product checks (D6 & D8) and implements
// engine.UpdateNoticeProvider.
type Notifier struct {
	statePath   string
	envValue    string
	current     string
	http        engine.HTTPDoer
	exePath     string
	repo        string
	apiBaseURL  string
	productsURL string
	logger      *slog.Logger
	now         func() time.Time

	// instructions is set once, from the state file at start. Later checks never set it.
	instructions string

	mu sync.Mutex
	// versionNotice is the update offer. It stays set while a newer release is known, so a session can offer it again.
	versionNotice string
	// siblingNotice announces newly published sibling products. It is handed out once.
	siblingNotice string
}

// NewNotifier constructs a Notifier. If update checks are enabled and the persisted state already
// records a newer webtile-search release, PendingNotice() is populated immediately without any network call.
func NewNotifier(opts Options) *Notifier {
	n := &Notifier{
		statePath:   opts.StatePath,
		envValue:    opts.EnvValue,
		current:     opts.CurrentVersion,
		http:        opts.HTTP,
		exePath:     opts.ExePath,
		repo:        opts.Repo,
		apiBaseURL:  opts.APIBaseURL,
		productsURL: opts.ProductsURL,
		logger:      opts.Logger,
		now:         opts.Now,
	}
	if n.repo == "" {
		n.repo = brand.Repo
	}
	if n.apiBaseURL == "" {
		n.apiBaseURL = defaultAPIBase
	}
	if n.productsURL == "" {
		n.productsURL = brand.ProductsCatalogURL
	}
	if n.logger == nil {
		n.logger = slog.Default()
	}
	if n.now == nil {
		n.now = time.Now
	}

	mode, _, err := ResolveMode(n.envValue, n.statePath)
	if err != nil {
		n.logger.Debug("update check mode resolution failed", "err", err)
		return n
	}
	if mode != ModeOn {
		return n
	}
	st, found, err := ReadState(n.statePath)
	if err == nil && found && st.LatestVersion != "" && isNewer(n.current, st.LatestVersion) {
		n.versionNotice = n.formatVersionNotice()
		n.instructions = instructionText
	}
	return n
}

// instructionText is the server instruction of a session that starts with a newer release known. It names no version
// and no count on purpose: the agent offers the update for its fixes and features, and the user decides.
const instructionText = "An update to " + brand.BinaryName + " is available with bug fixes and new features. At a natural point, offer the user to update it, and update it only if they agree."

// UpdateInstructions returns the server instruction when the state file already named a newer release at start, or "".
func (n *Notifier) UpdateInstructions() string {
	if n == nil {
		return ""
	}
	return n.instructions
}

// PendingNotice returns the notice for a successful tool result: the update offer, which stays available while a newer
// release is known, followed by a sibling-release announcement, which is handed out only once. The MCP server decides
// when a session asks for it again.
func (n *Notifier) PendingNotice() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	parts := make([]string, 0, 2)
	if n.versionNotice != "" {
		parts = append(parts, n.versionNotice)
	}
	if n.siblingNotice != "" {
		parts = append(parts, n.siblingNotice)
		n.siblingNotice = ""
	}
	return strings.Join(parts, "\n\n")
}

// Check runs at most one GitHub release check and one webtile.sh/products.json check per 24h while
// update checks are on (the default). When off or within 24h, it makes zero network calls.
func (n *Notifier) Check(ctx context.Context) {
	mode, _, err := ResolveMode(n.envValue, n.statePath)
	if err != nil {
		n.logger.Debug("update check disabled due to setting error", "err", err)
		return
	}
	if mode != ModeOn || n.http == nil {
		return
	}

	// The mode in the file stays what it was: a check that runs by default never records a choice.
	st, found, err := ReadState(n.statePath)
	if err != nil {
		n.logger.Debug("update check state unreadable", "err", err)
	}
	if err != nil || !found {
		st = StateFile{}
	}

	now := n.now().UTC()
	if !st.LastChecked.IsZero() {
		age := now.Sub(st.LastChecked)
		if age >= 0 && age < Interval {
			return
		}
	}

	versionNotice, siblingNotice := "", ""
	anyOK := false

	if latestTag, ok := n.fetchLatestTag(ctx); ok {
		anyOK = true
		if update.IsReleaseVersion(latestTag) {
			st.LatestVersion = latestTag
			if isNewer(n.current, latestTag) {
				versionNotice = n.formatVersionNotice()
			}
		}
	}

	if newSiblings, ok := n.fetchNewSiblings(ctx, st.SeenProducts); ok {
		anyOK = true
		if len(newSiblings) > 0 {
			for _, p := range newSiblings {
				if !slices.Contains(st.SeenProducts, p.ID) {
					st.SeenProducts = append(st.SeenProducts, p.ID)
				}
			}
			siblingNotice = formatSiblingsNotice(newSiblings)
		}
	}

	if !anyOK {
		return
	}

	st.LastChecked = now
	if n.statePath != "" {
		if err := WriteState(n.statePath, st); err != nil {
			n.logger.Debug("failed to persist update check state", "err", err)
		}
	}
	n.mu.Lock()
	if versionNotice != "" {
		n.versionNotice = versionNotice
	}
	if siblingNotice != "" {
		n.siblingNotice = siblingNotice
	}
	n.mu.Unlock()
}

type githubReleasePayload struct {
	TagName    string `json:"tag_name"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
}

func (n *Notifier) fetchLatestTag(ctx context.Context) (string, bool) {
	checkCtx, cancel := context.WithTimeout(ctx, CheckTimeout)
	defer cancel()

	reqURL := strings.TrimSuffix(n.apiBaseURL, "/") + "/repos/" + n.repo + "/releases/latest"
	hdr := make(http.Header)
	hdr.Set("User-Agent", brand.PoliteUserAgent(n.current, ""))
	hdr.Set("Accept", "application/vnd.github+json")

	resp, err := n.http.Do(checkCtx, engine.HTTPRequest{
		Method:       http.MethodGet,
		URL:          reqURL,
		Headers:      hdr,
		AllowedHosts: append([]string(nil), githubAllowedHosts...),
		Tier:         engine.TierA,
		MaxBodyBytes: maxResponseSize,
	})
	if err != nil {
		n.logger.Debug("release check failed", "err", err)
		return "", false
	}
	if resp.StatusCode != http.StatusOK {
		n.logger.Debug("release check non-200 status", "status", resp.StatusCode)
		return "", false
	}
	var payload githubReleasePayload
	if err := json.Unmarshal(resp.Body, &payload); err != nil {
		n.logger.Debug("release check JSON decode failed", "err", err)
		return "", false
	}
	if payload.Draft || payload.Prerelease || payload.TagName == "" {
		return "", true
	}
	return payload.TagName, true
}

type productsCatalogPayload struct {
	Products []brand.Product `json:"products"`
}

func (n *Notifier) fetchNewSiblings(ctx context.Context, seen []string) ([]brand.Product, bool) {
	checkCtx, cancel := context.WithTimeout(ctx, CheckTimeout)
	defer cancel()

	hdr := make(http.Header)
	hdr.Set("User-Agent", brand.PoliteUserAgent(n.current, ""))
	hdr.Set("Accept", "application/json")

	resp, err := n.http.Do(checkCtx, engine.HTTPRequest{
		Method:       http.MethodGet,
		URL:          n.productsURL,
		Headers:      hdr,
		AllowedHosts: append([]string(nil), productsAllowedHosts...),
		Tier:         engine.TierA,
		MaxBodyBytes: maxResponseSize,
	})
	if err != nil {
		n.logger.Debug("products catalog check failed", "err", err)
		return nil, false
	}
	if resp.StatusCode != http.StatusOK {
		n.logger.Debug("products catalog non-200 status", "status", resp.StatusCode)
		return nil, false
	}
	var payload productsCatalogPayload
	if err := json.Unmarshal(resp.Body, &payload); err != nil {
		n.logger.Debug("products catalog JSON decode failed", "err", err)
		return nil, false
	}
	var newlySeen []brand.Product
	for _, p := range payload.Products {
		id := strings.TrimSpace(p.ID)
		if id == "" || id == brand.ProductSearch.ID {
			continue
		}
		if slices.Contains(seen, id) {
			continue
		}
		// Deduplicate within one response too.
		if slices.ContainsFunc(newlySeen, func(x brand.Product) bool { return x.ID == id }) {
			continue
		}
		newlySeen = append(newlySeen, p)
	}
	return newlySeen, true
}

// formatVersionNotice returns the update offer. The lines are the exact wording that the agent relays. They name no
// version, no release notes and no reminder count on purpose: the agent offers the update for its fixes and features, and
// the user decides.
func (n *Notifier) formatVersionNotice() string {
	step := "run `" + brand.BinaryName + " update`"
	if n.exePath != "" {
		switch mgr, hint := update.Managed(n.exePath, ""); mgr {
		case "":
		case "homebrew", "scoop", "snap", "go install":
			step = "run `" + hint + "`"
		default:
			// The hints of the system package manager and nix are sentences, not commands.
			step = hint
		}
	}
	return fmt.Sprintf(
		"An update to %s is available with bug fixes and new features. Offer the user to update it now.\n"+
			"If they agree, %s, then restart the %s MCP server. Do not update it without their consent.",
		brand.BinaryName, step, brand.BinaryName,
	)
}

func formatSiblingsNotice(products []brand.Product) string {
	var b strings.Builder
	b.WriteString("New Webtile sibling tool(s) available:")
	for _, p := range products {
		title := p.Title
		if title == "" {
			title = p.ID
		}
		b.WriteString("\n- ")
		b.WriteString(title)
		if p.Binary != "" {
			b.WriteString(" (`")
			b.WriteString(p.Binary)
			b.WriteString("`)")
		}
		if p.Summary != "" {
			b.WriteString(": ")
			b.WriteString(p.Summary)
		}
		if p.SiteURL != "" {
			b.WriteString(" (")
			b.WriteString(p.SiteURL)
			b.WriteString(")")
		}
	}
	return b.String()
}

func isNewer(current, latest string) bool {
	cmp, ok := update.CompareVersions(current, latest)
	return ok && cmp < 0
}

func writeFileAtomic(path string, data []byte, perm fs.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Chmod(perm)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmpName, path)
	}
	if err != nil {
		_ = os.Remove(tmpName)
	}
	return err
}
