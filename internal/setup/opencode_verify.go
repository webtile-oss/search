package setup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/webtile-oss/search/internal/brand"
	"github.com/webtile-oss/search/internal/harnesscan"
)

// opencode 2 writes MCP servers to mcp.servers, while opencode 1 releases before 1.18 accept only
// server names directly under mcp and also reject the 2.x SQLite schema in opencode.db. A machine
// can carry both (for example a 2.x CLI on PATH and a stale 1.x copy from another installer).
// Setup therefore treats the active binary (bins[0]) as a hard verification gate—restoring all
// snapshotted config files on failure—while reporting incompatible or failing secondary installs
// (bins[1:]) as non-fatal notes without rolling back the verified active install.

// opencodeConfigFiles returns the 5 global opencode config files that "opencode mcp add --global"
// may edit or create. XDG_CONFIG_HOME is honored only when non-empty and absolute.
func opencodeConfigFiles(env Env) []string {
	base := strings.TrimSpace(env.getenv("XDG_CONFIG_HOME"))
	if base == "" || !filepath.IsAbs(base) {
		if env.Home == "" {
			return nil
		}
		base = filepath.Join(env.Home, ".config")
	}
	dir := filepath.Join(base, "opencode")
	return []string{
		filepath.Join(dir, "opencode.json"),
		filepath.Join(dir, "opencode.jsonc"),
		filepath.Join(dir, ".opencode", "opencode.json"),
		filepath.Join(dir, ".opencode", "opencode.jsonc"),
		filepath.Join(dir, "config.json"),
	}
}

// fileSnapshot is the state of one file before setup changed it.
type fileSnapshot struct {
	path   string
	data   []byte
	mode   fs.FileMode
	exists bool
}

func snapshotFiles(paths []string) ([]fileSnapshot, error) {
	snaps := make([]fileSnapshot, 0, len(paths))
	for _, p := range paths {
		info, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			snaps = append(snaps, fileSnapshot{path: p})
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%s is not a regular file", p)
		}
		data, err := os.ReadFile(p) //nolint:gosec // G304: the user's own opencode config file.
		if err != nil {
			return nil, err
		}
		snaps = append(snaps, fileSnapshot{path: p, data: data, mode: info.Mode().Perm(), exists: true})
	}
	return snaps, nil
}

// restoreFiles puts every snapshotted file back as it was: rewritten when it existed, removed when it did not.
func restoreFiles(snaps []fileSnapshot) error {
	var errs []error
	for _, s := range snaps {
		if !s.exists {
			if err := os.Remove(s.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
			continue
		}
		current, err := os.ReadFile(s.path)
		if err == nil && string(current) == string(s.data) {
			continue
		}
		if err := os.WriteFile(s.path, s.data, s.mode); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// opencodeInstallPaths are the places opencode installers put the binary besides PATH.
func opencodeInstallPaths(env Env) []string {
	paths := []string{
		"/opt/homebrew/bin/opencode",
		"/usr/local/bin/opencode",
		"/usr/bin/opencode",
	}
	if env.Home != "" {
		paths = append(paths,
			filepath.Join(env.Home, ".opencode", "bin", "opencode"),
			filepath.Join(env.Home, ".bun", "bin", "opencode"),
			filepath.Join(env.Home, ".local", "bin", "opencode"),
			filepath.Join(env.Home, ".npm-global", "bin", "opencode"),
		)
	}
	return paths
}

// opencodeBinaries returns activeBin at index 0 followed by every other distinct opencode
// executable found by the harness scan (including non-standard PATH directories) and in standard
// installer directories, deduplicated by resolved symlink target.
func opencodeBinaries(env Env, activeBin string, scanned []harnesscan.Binary) []string {
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		if p == "" {
			return
		}
		key := p
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			key = resolved
		}
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, p)
	}
	add(activeBin)
	for _, b := range scanned {
		add(b.Path)
	}
	for _, p := range opencodeInstallPaths(env) {
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			add(p)
		}
	}
	return out
}

// opencodeVersion parses (major, minor, raw) from "<bin> --version" after stripping ANSI escapes.
func opencodeVersion(ctx context.Context, env Env, dir, bin string) (major, minor int, raw string, ok bool) {
	res, err := env.runCommand(ctx, dir, bin, []string{"--version"})
	if err != nil || res.ExitCode != 0 {
		return 0, 0, "", false
	}
	raw = strings.TrimSpace(stripANSI(res.Stdout))
	match := versionPattern.FindStringSubmatch(raw)
	if match == nil {
		return 0, 0, raw, false
	}
	maj, errMaj := strconv.Atoi(match[1])
	minVal, errMin := strconv.Atoi(match[2])
	if errMaj != nil || errMin != nil {
		return 0, 0, raw, false
	}
	return maj, minVal, raw, true
}

// formatOpencodeLabel returns a clean human label without duplicating "opencode " when raw already
// carries that prefix (for example "opencode v2.5.1" vs "1.14.28").
func formatOpencodeLabel(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "opencode"
	}
	lower := strings.ToLower(raw)
	if lower == "opencode" || strings.HasPrefix(lower, "opencode ") {
		return raw
	}
	return "opencode " + raw
}

// opencodeConfigArgs returns the command that prints bin's parsed config without starting MCP servers.
// opencode 2 needs --standalone so a running background service with an older view is not queried.
func opencodeConfigArgs(major int) []string {
	if major >= 2 {
		return []string{"debug", "config", "--standalone"}
	}
	return []string{"debug", "config"}
}

func opencodeVersionSupported(major, minor int, ok bool) bool {
	if !ok {
		return false
	}
	return major > opencodeMinMajor || (major == opencodeMinMajor && minor >= opencodeMinMinor)
}

// verifyOpencodeReaders verifies the active opencode binary (bins[0]) as a hard gate and checks any
// secondary installs (bins[1:]) as non-fatal warnings. Incompatible secondary installs (< 2.3 or
// unreadable --version) are reported via --version only and never run debug config.
func verifyOpencodeReaders(ctx context.Context, env Env, dir string, bins []string) (warnings []string, err error) {
	if len(bins) == 0 {
		return nil, nil
	}

	activeBin := bins[0]
	activeMajor, _, activeRaw, _ := opencodeVersion(ctx, env, dir, activeBin)
	activeLabel := formatOpencodeLabel(activeRaw)

	res, runErr := env.runCommand(ctx, dir, activeBin, opencodeConfigArgs(activeMajor))
	if runErr != nil {
		return nil, fmt.Errorf("could not check the config with opencode at %s: %w", activeBin, runErr)
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("%s at %s cannot read the opencode config (%s); upgrade or remove that opencode and run %s setup again",
			activeLabel, activeBin, firstLines(res.Stdout+"\n"+res.Stderr, 2), brand.BinaryName)
	}
	found, listErr := opencodeListsServer(res)
	if listErr != nil {
		return nil, fmt.Errorf("%s at %s printed a config setup cannot read: %w", activeLabel, activeBin, listErr)
	}
	if !found {
		return nil, fmt.Errorf("%s at %s does not see %s in the opencode config", activeLabel, activeBin, setupServerName)
	}

	for _, secBin := range bins[1:] {
		secMajor, secMinor, secRaw, secOK := opencodeVersion(ctx, env, dir, secBin)
		secLabel := formatOpencodeLabel(secRaw)
		if !opencodeVersionSupported(secMajor, secMinor, secOK) {
			warnings = append(warnings, fmt.Sprintf(
				"older %s at %s cannot read opencode 2.x config (%s at %s is verified); upgrade or remove the older copy",
				secLabel, secBin, activeLabel, activeBin,
			))
			continue
		}
		secRes, secErr := env.runCommand(ctx, dir, secBin, opencodeConfigArgs(secMajor))
		if secErr != nil {
			warnings = append(warnings, fmt.Sprintf(
				"could not check the opencode config with secondary %s at %s (%s); %s at %s is verified",
				secLabel, secBin, stripANSI(secErr.Error()), activeLabel, activeBin,
			))
			continue
		}
		if secRes.ExitCode != 0 {
			warnings = append(warnings, fmt.Sprintf(
				"secondary %s at %s cannot read the opencode config (%s); %s at %s is verified",
				secLabel, secBin, firstLines(secRes.Stdout+"\n"+secRes.Stderr, 2), activeLabel, activeBin,
			))
			continue
		}
		secFound, secListErr := opencodeListsServer(secRes)
		if secListErr != nil {
			warnings = append(warnings, fmt.Sprintf(
				"secondary %s at %s printed a config setup cannot read (%s); %s at %s is verified",
				secLabel, secBin, stripANSI(secListErr.Error()), activeLabel, activeBin,
			))
			continue
		}
		if !secFound {
			warnings = append(warnings, fmt.Sprintf(
				"secondary %s at %s does not see %s in the opencode config (%s at %s is verified)",
				secLabel, secBin, setupServerName, activeLabel, activeBin,
			))
		}
	}
	return warnings, nil
}

// opencodeListsServer reports whether "opencode debug config" output lists the server, under mcp.servers (opencode 2)
// or directly under mcp (opencode 1). opencode 1 prints one config object; opencode 2 prints a list of sources. Setup
// runs it only to check the result of its own add, never to inspect the state before a plan.
func opencodeListsServer(res CommandResult) (bool, error) {
	if res.ExitCode != 0 {
		return false, res.describe("opencode debug config failed")
	}
	type mcpHolder struct {
		MCP map[string]json.RawMessage `json:"mcp"`
	}
	has := func(h mcpHolder) bool {
		if _, ok := h.MCP[setupServerName]; ok {
			return true
		}
		var servers map[string]json.RawMessage
		if raw, ok := h.MCP["servers"]; ok && json.Unmarshal(raw, &servers) == nil {
			_, ok := servers[setupServerName]
			return ok
		}
		return false
	}
	out := strings.TrimSpace(stripANSI(res.Stdout))
	if strings.HasPrefix(out, "[") {
		var sources []struct {
			Info mcpHolder `json:"info"`
		}
		if err := json.Unmarshal([]byte(out), &sources); err != nil {
			return false, fmt.Errorf("parse opencode debug config: %w", err)
		}
		for _, s := range sources {
			if has(s.Info) {
				return true, nil
			}
		}
		return false, nil
	}
	var cfg mcpHolder
	if err := json.Unmarshal([]byte(out), &cfg); err != nil {
		return false, fmt.Errorf("parse opencode debug config: %w", err)
	}
	return has(cfg), nil
}

// firstLines returns the first n non-empty lines of s (with ANSI escapes stripped), joined with "; ".
func firstLines(s string, n int) string {
	s = stripANSI(s)
	var lines []string
	for line := range strings.SplitSeq(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		lines = append(lines, line)
		if len(lines) == n {
			break
		}
	}
	return strings.Join(lines, "; ")
}
