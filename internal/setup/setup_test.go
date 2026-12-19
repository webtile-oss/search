package setup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/webtile-oss/search/internal/agentskill"
	"github.com/webtile-oss/search/internal/updatecheck"
)

type recordedCmd struct {
	dir     string
	bin     string
	args    []string
	environ []string
}

// fakeHost is a machine with fake agent tools. The tools are executable stand-ins on PATH that the harness scan finds by
// stat; setup runs them only to add or remove the server, and the fake RunCommand answers by writing or deleting the same
// configuration files that the real tools write, which is where setup reads the state from.
type fakeHost struct {
	t               *testing.T
	home            string
	configDir       string
	cacheDir        string
	cwd             string
	binDir          string
	exePath         string
	onPath          map[string]string
	envVars         map[string]string
	goos            string
	now             time.Time
	euid            int
	opencodeVersion string
	// opencodeVersionFor, when set, overrides opencodeVersion for a specific binary path.
	opencodeVersionFor func(bin string) string
	// opencodeRejects, when set, makes "debug config" of the opencode at bin fail with its message.
	opencodeRejects func(bin string) string
	// opencodeOmitsServer, when set and returning true for bin, makes "debug config" omit webtile-search.
	opencodeOmitsServer func(bin string) bool
	// opencodeWritePath, when set, overrides the config file that fake "opencode mcp add" edits.
	opencodeWritePath string
	terminalInput     *string
	cmds              []recordedCmd
}

func newFakeHost(t *testing.T, tools ...string) *fakeHost {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	configDir := filepath.Join(root, "config")
	cacheDir := filepath.Join(root, "cache")
	cwd := filepath.Join(root, "work")
	binDir := filepath.Join(root, "bin")
	for _, d := range []string{home, configDir, cacheDir, cwd, binDir} {
		if err := os.MkdirAll(d, 0o755); err != nil { //nolint:gosec // test dir
			t.Fatal(err)
		}
	}
	exePath := filepath.Join(binDir, "webtile-search")
	if err := os.WriteFile(exePath, []byte("fake"), 0o755); err != nil { //nolint:gosec // test bin
		t.Fatal(err)
	}
	h := &fakeHost{
		t:               t,
		home:            home,
		configDir:       configDir,
		cacheDir:        cacheDir,
		cwd:             cwd,
		binDir:          binDir,
		exePath:         exePath,
		onPath:          map[string]string{"webtile-search": exePath},
		envVars:         map[string]string{"PATH": binDir},
		goos:            runtime.GOOS,
		now:             time.Date(2026, 12, 10, 6, 0, 0, 0, time.UTC),
		euid:            1000,
		opencodeVersion: "2.3.1",
	}
	for _, tool := range tools {
		if tool == "cursor" {
			if err := os.MkdirAll(filepath.Join(home, ".cursor"), 0o700); err != nil {
				t.Fatal(err)
			}
			continue
		}
		path := filepath.Join(binDir, tool)
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // test bin
			t.Fatal(err)
		}
		h.onPath[tool] = path
	}
	return h
}

func (h *fakeHost) env() Env {
	return Env{
		Home:          h.home,
		UserConfigDir: func() (string, error) { return h.configDir, nil },
		UserCacheDir:  func() (string, error) { return h.cacheDir, nil },
		Cwd:           h.cwd,
		Getenv:        func(k string) string { return h.envVars[k] },
		Environ: func() []string {
			var out []string
			for k, v := range h.envVars {
				out = append(out, k+"="+v)
			}
			return out
		},
		GOOS: h.goos,
		LookPath: func(file string) (string, error) {
			if p, ok := h.onPath[file]; ok {
				return p, nil
			}
			return "", exec.ErrNotFound
		},
		Executable: func() (string, error) { return h.exePath, nil },
		Argv0:      h.exePath,
		Euid:       h.euid,
		OpenTerminal: func() (io.ReadCloser, error) {
			if h.terminalInput == nil {
				return nil, errors.New("no tty")
			}
			return io.NopCloser(strings.NewReader(*h.terminalInput)), nil
		},
		Now:        func() time.Time { return h.now },
		RunCommand: h.runCommand,
	}
}

// entryFile returns the file in which tool keeps the user-scope entry, as the harness scan reads it.
func (h *fakeHost) entryFile(tool string) string {
	return h.entryFileFor(tool, func(k string) string { return h.envVars[k] })
}

// entryFileFor is entryFile for a tool that runs with the environment getenv reads, which is the child environment when
// the tool is run by setup.
func (h *fakeHost) entryFileFor(tool string, getenv func(string) string) string {
	dirOr := func(name, fallback string) string {
		if v := getenv(name); v != "" {
			return v
		}
		return fallback
	}
	switch tool {
	case "claude":
		if v := getenv("CLAUDE_CONFIG_DIR"); v != "" {
			return filepath.Join(v, ".claude.json")
		}
		return filepath.Join(h.home, ".claude.json")
	case "agy":
		return filepath.Join(h.home, ".gemini", "config", "mcp_config.json")
	case "codex":
		return filepath.Join(dirOr("CODEX_HOME", filepath.Join(h.home, ".codex")), "config.toml")
	case "grok":
		return filepath.Join(h.home, ".grok", "config.toml")
	case "pi":
		return filepath.Join(dirOr("PI_CODING_AGENT_DIR", filepath.Join(h.home, ".pi", "agent")), "mcp.json")
	case "opencode":
		return filepath.Join(h.home, ".config", "opencode", "opencode.json")
	}
	h.t.Fatalf("no entry file for %q", tool)
	return ""
}

// writeEntry registers the server in tool's configuration with command, as the tool's own add command does.
func (h *fakeHost) writeEntry(tool, command string) {
	h.t.Helper()
	h.writeEntryAt(h.entryFile(tool), tool, command)
}

func (h *fakeHost) writeEntryAt(path, tool, command string) {
	h.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		h.t.Fatal(err)
	}
	var body string
	switch tool {
	case "codex", "grok":
		body = fmt.Sprintf("[mcp_servers.webtile-search]\ncommand = %q\nargs = [\"mcp\"]\n", command)
	case "opencode":
		body = fmt.Sprintf(`{"mcp":{"servers":{"webtile-search":{"type":"local","command":[%q,"mcp"]}}}}`, command)
	default:
		body = fmt.Sprintf(`{"mcpServers":{"webtile-search":{"command":%q,"args":["mcp"]}}}`, command)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

// removeEntry removes the server from tool's configuration, as the tool's own remove command does.
func (h *fakeHost) removeEntry(path string) {
	h.t.Helper()
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		h.t.Fatal(err)
	}
}

// isRegistered reports whether the harness scan finds the server in tool's user scope.
func (h *fakeHost) isRegistered(tool string) bool {
	h.t.Helper()
	hs := Scan(h.env()).Harness(tool)
	return hs != nil && hs.User() != nil
}

// afterDashes returns the argument that follows "--", which is the command that an add registers.
func afterDashes(args []string) string {
	if i := slices.Index(args, "--"); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

// flagValue returns the argument following flag in args, or "" when absent.
func flagValue(args []string, flag string) string {
	for i := range len(args) - 1 {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}

func (h *fakeHost) writePiEntryAt(path, command, exposure string) {
	h.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		h.t.Fatal(err)
	}
	extra := ""
	if exposure != "" {
		extra = fmt.Sprintf(`,"exposure":%q`, exposure)
	}
	body := fmt.Sprintf(`{"mcpServers":{"webtile-search":{"command":%q,"args":["mcp"]%s}}}`, command, extra)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func (h *fakeHost) runCommand(_ context.Context, dir, bin string, args, environ []string) (CommandResult, error) {
	h.cmds = append(h.cmds, recordedCmd{dir: dir, bin: bin, args: append([]string(nil), args...), environ: append([]string(nil), environ...)})
	tool := filepath.Base(bin)
	if tool == "opencode" {
		return h.runOpencode(bin, args)
	}
	// The tool writes where its own environment points, which for a relative CODEX_HOME is not where the test process does.
	childGetenv := func(key string) string {
		for _, kv := range environ {
			if v, ok := strings.CutPrefix(kv, key+"="); ok {
				return v
			}
		}
		return ""
	}
	if len(args) >= 2 && args[0] == "mcp" {
		path := h.entryFileFor(tool, childGetenv)
		switch args[1] {
		case "add":
			if tool == "pi" {
				h.writePiEntryAt(path, afterDashes(args), flagValue(args, "--exposure"))
			} else {
				h.writeEntryAt(path, tool, afterDashes(args))
			}
			if tool == "agy" {
				return CommandResult{Stdout: `Added MCP server "webtile-search" (stdio)` + "\n"}, nil
			}
			return CommandResult{}, nil
		case "remove":
			h.removeEntry(path)
			return CommandResult{}, nil
		}
	}
	return CommandResult{ExitCode: 1, Stderr: "unexpected command"}, nil
}

func (h *fakeHost) runOpencode(bin string, args []string) (CommandResult, error) {
	switch {
	case slices.Equal(args, []string{"--version"}):
		ver := h.opencodeVersion
		if h.opencodeVersionFor != nil {
			if override := h.opencodeVersionFor(bin); override != "" {
				ver = override
			}
		}
		return CommandResult{Stdout: ver + "\n"}, nil
	case slices.Equal(args, []string{"debug", "config", "--standalone"}) || slices.Equal(args, []string{"debug", "config"}):
		if h.opencodeRejects != nil {
			if msg := h.opencodeRejects(bin); msg != "" {
				return CommandResult{ExitCode: 1, Stderr: msg}, nil
			}
		}
		if h.opencodeOmitsServer != nil && h.opencodeOmitsServer(bin) {
			return CommandResult{Stdout: `[{"type":"directory","path":"x"}]`}, nil
		}
		if h.isRegistered("opencode") || h.opencodeWritePath != "" {
			return CommandResult{Stdout: `[{"type":"document","path":"x","info":{"mcp":{"servers":{"webtile-search":{"type":"local","command":["webtile-search","mcp"]}}}}}]`}, nil
		}
		return CommandResult{Stdout: `[{"type":"directory","path":"x"}]`}, nil
	case len(args) >= 2 && args[0] == "mcp" && args[1] == "add":
		if h.opencodeWritePath != "" {
			h.writeEntryAt(h.opencodeWritePath, "opencode", afterDashes(args))
		} else {
			h.writeEntry("opencode", afterDashes(args))
		}
		return CommandResult{}, nil
	}
	return CommandResult{ExitCode: 1, Stderr: "unexpected command"}, nil
}

func TestSetupYesLeavesUpdateCheckOnByDefault(t *testing.T) {
	t.Parallel()
	h := newFakeHost(t, "claude", "agy", "codex", "cursor", "pi", "opencode")
	var out, errOut bytes.Buffer

	code := Run(context.Background(), Options{Yes: true}, h.env(), &out, &errOut)
	if code != ExitOK {
		t.Fatalf("Run = %d, stderr=%s\nstdout=%s", code, errOut.String(), out.String())
	}

	// Setup writes no update-check.json: the check is on by default, and only --update-check=off records a choice.
	ucPath := updatecheck.SettingPathIn(h.configDir)
	if _, found, err := updatecheck.ReadState(ucPath); err != nil || found {
		t.Fatalf("update-check state after --yes: found=%v err=%v, want no file", found, err)
	}
	mode, source, err := updatecheck.ResolveMode("", ucPath)
	if err != nil {
		t.Fatal(err)
	}
	if mode != updatecheck.ModeOn || source != updatecheck.SourceDefault {
		t.Fatalf("update-check after --yes = %q from %q, want on by default", mode, source)
	}
	if !strings.Contains(out.String(), updateCheckDefaultLine) {
		t.Fatalf("stdout does not report the default:\n%s", out.String())
	}

	for _, name := range []string{"claude", "agy", "codex", "pi", "opencode"} {
		if !h.isRegistered(name) {
			t.Errorf("harness %s not registered", name)
		}
	}

	// Verify Cursor mcp.json created with 0600 perms and webtile-search entry.
	cursorPath := filepath.Join(h.home, ".cursor", "mcp.json")
	raw, err := os.ReadFile(cursorPath) //nolint:gosec // test file
	if err != nil {
		t.Fatalf("read cursor mcp.json: %v", err)
	}
	if !strings.Contains(string(raw), `"webtile-search"`) || !strings.Contains(string(raw), `"mcp"`) {
		t.Fatalf("cursor mcp.json missing entry:\n%s", raw)
	}
	if runtime.GOOS != "windows" {
		info, _ := os.Stat(cursorPath)
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("cursor mcp.json perm = %04o, want 0600", info.Mode().Perm())
		}
	}

	// Verify SKILL.md written in all skill dirs.
	for _, rel := range skillDirSpecs {
		skillPath := filepath.Join(h.home, rel, agentskill.SkillName, agentskill.FileName)
		data, err := os.ReadFile(skillPath) //nolint:gosec // test file
		if err != nil {
			t.Fatalf("missing skill %s: %v", skillPath, err)
		}
		if !agentskill.IsManaged(data) {
			t.Fatalf("skill %s missing managed marker", skillPath)
		}
	}
}

func TestSetupExplicitUpdateCheckAndNoPrompt(t *testing.T) {
	t.Parallel()
	// 1. Explicit --update-check=on with --yes enables mode="on".
	h1 := newFakeHost(t, "claude")
	var out1, err1 bytes.Buffer
	if code := Run(context.Background(), Options{Yes: true, Harness: "claude", UpdateCheck: "on"}, h1.env(), &out1, &err1); code != ExitOK {
		t.Fatalf("Run --update-check=on = %d: %s", code, err1.String())
	}
	st1, found, err := updatecheck.ReadState(updatecheck.SettingPathIn(h1.configDir))
	if err != nil || !found || st1.Mode != updatecheck.ModeOn {
		t.Fatalf("expected mode=on, got found=%v st=%+v err=%v", found, st1, err)
	}

	// 2. An interactive run asks only about the tools, never about the update check, and writes no setting.
	h2 := newFakeHost(t, "claude")
	answers := "y\n"
	h2.terminalInput = &answers
	var out2, err2 bytes.Buffer
	if code := Run(context.Background(), Options{Harness: "claude"}, h2.env(), &out2, &err2); code != ExitOK {
		t.Fatalf("Run interactive = %d: %s", code, err2.String())
	}
	if strings.Contains(err2.String(), "Check GitHub once a day") {
		t.Fatalf("interactive run asked about the update check: %q", err2.String())
	}
	if _, found, err := updatecheck.ReadState(updatecheck.SettingPathIn(h2.configDir)); err != nil || found {
		t.Fatalf("interactive run wrote the update-check state: found=%v err=%v", found, err)
	}

	// 3. Explicit --update-check=off records the choice.
	h3 := newFakeHost(t, "claude")
	var out3, err3 bytes.Buffer
	if code := Run(context.Background(), Options{Yes: true, Harness: "claude", UpdateCheck: "off"}, h3.env(), &out3, &err3); code != ExitOK {
		t.Fatalf("Run --update-check=off = %d: %s", code, err3.String())
	}
	st3, found, err := updatecheck.ReadState(updatecheck.SettingPathIn(h3.configDir))
	if err != nil || !found || st3.Mode != updatecheck.ModeOff {
		t.Fatalf("expected mode=off, got found=%v st=%+v err=%v", found, st3, err)
	}
}

func TestCursorPreservesUnrelatedEntriesCreatesBackupAndRefusesSymlink(t *testing.T) {
	t.Parallel()
	h := newFakeHost(t, "cursor")
	cursorPath := filepath.Join(h.home, ".cursor", "mcp.json")
	orig := `{
  "mcpServers": {
    "other-tool": {
      "command": "other",
      "port": 4242
    }
  },
  "userPreference": true
}
`
	if err := os.WriteFile(cursorPath, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	if code := Run(context.Background(), Options{Yes: true, Harness: "cursor"}, h.env(), &out, &errOut); code != ExitOK {
		t.Fatalf("Run cursor = %d: %s", code, errOut.String())
	}

	updated, err := os.ReadFile(cursorPath) //nolint:gosec // test file
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(updated), `"other-tool"`) || !strings.Contains(string(updated), `"userPreference": true`) || !strings.Contains(string(updated), `"webtile-search"`) {
		t.Fatalf("cursor mcp.json did not preserve unrelated entries:\n%s", updated)
	}

	backupPath := cursorBackupPath(cursorPath, h.now)
	backupData, err := os.ReadFile(backupPath) //nolint:gosec // test file
	if err != nil || string(backupData) != orig {
		t.Fatalf("backup mismatch: err=%v data=%q", err, string(backupData))
	}

	// Undo removes only webtile-search and keeps other-tool.
	h.now = h.now.Add(time.Minute)
	if code := Run(context.Background(), Options{Yes: true, Undo: true, Harness: "cursor"}, h.env(), &out, &errOut); code != ExitOK {
		t.Fatalf("Undo cursor = %d: %s", code, errOut.String())
	}
	afterUndo, _ := os.ReadFile(cursorPath) //nolint:gosec // test file
	if strings.Contains(string(afterUndo), `"webtile-search"`) || !strings.Contains(string(afterUndo), `"other-tool"`) {
		t.Fatalf("unexpected cursor mcp.json after undo:\n%s", afterUndo)
	}

	// Two edits in the same second (or even identical timestamp) must never collide on backup creation.
	f1, err := loadCursorMCP(cursorPath)
	if err != nil {
		t.Fatalf("loadCursorMCP: %v", err)
	}
	f1, err = f1.withServer(cursorEntry("/bin/webtile-search"))
	if err != nil {
		t.Fatalf("withServer: %v", err)
	}
	sameSecond := time.Date(2026, 12, 10, 7, 0, 0, 100, time.UTC)
	if _, err := f1.save(sameSecond); err != nil {
		t.Fatalf("first same-second save: %v", err)
	}
	f2, err := loadCursorMCP(cursorPath)
	if err != nil {
		t.Fatalf("loadCursorMCP 2: %v", err)
	}
	f2, err = f2.withServer(nil)
	if err != nil {
		t.Fatalf("withServer 2: %v", err)
	}
	if _, err := f2.save(sameSecond.Add(500 * time.Nanosecond)); err != nil {
		t.Fatalf("second same-second save (nanosecond diff): %v", err)
	}
	f3, err := loadCursorMCP(cursorPath)
	if err != nil {
		t.Fatalf("loadCursorMCP 3: %v", err)
	}
	f3, err = f3.withServer(cursorEntry("/bin/webtile-search"))
	if err != nil {
		t.Fatalf("withServer 3: %v", err)
	}
	if _, err := f3.save(sameSecond); err != nil {
		t.Fatalf("third save with identical timestamp (counter fallback): %v", err)
	}

	// Refuses symlink target.
	if runtime.GOOS != "windows" {
		target := filepath.Join(h.home, "real.json")
		_ = os.WriteFile(target, []byte(`{}`), 0o600)
		_ = os.Remove(cursorPath)
		if err := os.Symlink(target, cursorPath); err != nil {
			t.Fatal(err)
		}
		var outSym, errSym bytes.Buffer
		if code := Run(context.Background(), Options{Yes: true, Harness: "cursor"}, h.env(), &outSym, &errSym); code != ExitFailure {
			t.Fatalf("expected ExitFailure on symlink mcp.json, got %d: %s", code, outSym.String())
		}
	}
}

func TestDryRunUndoValidationAndCheckHarnesses(t *testing.T) {
	t.Parallel()
	h := newFakeHost(t, "claude", "codex")
	var out, errOut bytes.Buffer

	// DryRun runs zero commands and writes zero files.
	if code := Run(context.Background(), Options{DryRun: true, UpdateCheck: "on"}, h.env(), &out, &errOut); code != ExitOK {
		t.Fatalf("DryRun = %d: %s", code, errOut.String())
	}
	if len(h.cmds) != 0 {
		t.Fatalf("DryRun ran %d commands, want 0", len(h.cmds))
	}
	if _, err := os.Stat(updatecheck.SettingPathIn(h.configDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("DryRun wrote update-check.json")
	}

	// Root refusal and --allow-root.
	h.euid = 0
	if code := Run(context.Background(), Options{Yes: true}, h.env(), &out, &errOut); code != ExitUsage {
		t.Fatalf("root without --allow-root = %d, want ExitUsage", code)
	}
	if code := Run(context.Background(), Options{Yes: true, AllowRoot: true, Harness: "claude"}, h.env(), &out, &errOut); code != ExitOK {
		t.Fatalf("root with --allow-root = %d: %s", code, errOut.String())
	}
	h.euid = 1000

	// Invalid args.
	if code := Run(context.Background(), Options{Harness: "unknown"}, h.env(), &out, &errOut); code != ExitUsage {
		t.Fatalf("unknown harness = %d, want ExitUsage", code)
	}
	if code := Run(context.Background(), Options{UpdateCheck: "maybe"}, h.env(), &out, &errOut); code != ExitUsage {
		t.Fatalf("invalid update-check = %d, want ExitUsage", code)
	}
	if code := Run(context.Background(), Options{Undo: true, UpdateCheck: "on"}, h.env(), &out, &errOut); code != ExitUsage {
		t.Fatalf("undo+update-check = %d, want ExitUsage", code)
	}

	// CheckHarnesses reflects installed & connected state.
	statuses := CheckHarnesses(context.Background(), h.env())
	if len(statuses) != 6 {
		t.Fatalf("CheckHarnesses len = %d, want 6", len(statuses))
	}
	if statuses[0].Name != "claude" || !statuses[0].Installed || !statuses[0].Connected || !statuses[0].SkillInstalled {
		t.Fatalf("unexpected claude status: %+v", statuses[0])
	}

	// Foreign SKILL.md is preserved untouched.
	foreignSkill := filepath.Join(h.home, codexSkillsDir, agentskill.SkillName, agentskill.FileName)
	_ = os.MkdirAll(filepath.Dir(foreignSkill), 0o750)
	_ = os.WriteFile(foreignSkill, []byte("# user custom skill\n"), 0o600)
	if code := Run(context.Background(), Options{Yes: true, Harness: "codex"}, h.env(), &out, &errOut); code != ExitOK {
		t.Fatalf("codex setup = %d: %s", code, errOut.String())
	}
	gotForeign, _ := os.ReadFile(foreignSkill) //nolint:gosec // test file
	if string(gotForeign) != "# user custom skill\n" {
		t.Fatalf("foreign SKILL.md was overwritten: %q", string(gotForeign))
	}

	// Undo removes claude registration and claude SKILL.md, leaves foreign codex SKILL.md untouched.
	if code := Run(context.Background(), Options{Yes: true, Undo: true}, h.env(), &out, &errOut); code != ExitOK {
		t.Fatalf("undo = %d: %s", code, errOut.String())
	}
	if h.isRegistered("claude") {
		t.Fatal("claude still registered after undo")
	}
	if _, err := os.Stat(foreignSkill); err != nil {
		t.Fatalf("undo deleted foreign skill: %v", err)
	}
}

func TestSetupGrokCLIAndCursorFallbackAlias(t *testing.T) {
	t.Parallel()

	harnesses := ValidHarnesses()
	if !slices.Contains(harnesses, "grok") || !slices.Contains(harnesses, "cursor") {
		t.Fatalf("ValidHarnesses() = %v, want both grok and cursor", harnesses)
	}

	t.Run("grok CLI on PATH via --harness grok,cursor deduplicates and supports cursor alias undo", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "grok")
		var out, errOut bytes.Buffer

		if code := Run(context.Background(), Options{Yes: true, Harness: "grok,cursor", UpdateCheck: "off"}, h.env(), &out, &errOut); code != ExitOK {
			t.Fatalf("Run grok,cursor = %d: stderr=%s stdout=%s", code, errOut.String(), out.String())
		}
		if !h.isRegistered("grok") {
			t.Fatal("expected grok CLI to register webtile-search")
		}
		addCalls := 0
		for _, c := range h.cmds {
			if filepath.Base(c.bin) == "grok" && len(c.args) >= 2 && c.args[0] == "mcp" && c.args[1] == "add" {
				addCalls++
			}
		}
		if addCalls != 1 {
			t.Fatalf("grok mcp add calls = %d, want 1 (deduplicated)", addCalls)
		}

		skillPath := filepath.Join(h.home, agentsSkillsDir, agentskill.SkillName, agentskill.FileName)
		if data, err := os.ReadFile(skillPath); err != nil || !agentskill.IsManaged(data) { //nolint:gosec // test file
			t.Fatalf("expected managed skill for grok at %s: err=%v", skillPath, err)
		}

		statuses := CheckHarnesses(context.Background(), h.env())
		var grokStatus HarnessStatus
		for _, st := range statuses {
			if st.Name == "grok" {
				grokStatus = st
			}
		}
		if !grokStatus.Installed || !grokStatus.Connected || grokStatus.Via != "cli" {
			t.Fatalf("unexpected grok status: %+v", grokStatus)
		}

		out.Reset()
		errOut.Reset()
		if code := Run(context.Background(), Options{Yes: true, Undo: true, Harness: "cursor"}, h.env(), &out, &errOut); code != ExitOK {
			t.Fatalf("Undo via cursor alias = %d: stderr=%s", code, errOut.String())
		}
		if h.isRegistered("grok") {
			t.Fatal("undo via cursor alias left webtile-search registered in grok")
		}
	})

	t.Run("cursor fallback when grok CLI absent accepts both cursor and grok aliases", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "cursor") // creates ~/.cursor without grok on PATH
		var out, errOut bytes.Buffer

		if code := Run(context.Background(), Options{Yes: true, Harness: "grok", UpdateCheck: "off"}, h.env(), &out, &errOut); code != ExitOK {
			t.Fatalf("Run grok fallback = %d: stderr=%s stdout=%s", code, errOut.String(), out.String())
		}
		cursorPath := filepath.Join(h.home, ".cursor", "mcp.json")
		raw, err := os.ReadFile(cursorPath) //nolint:gosec // test file
		if err != nil {
			t.Fatalf("read cursor mcp.json: %v", err)
		}
		if !strings.Contains(string(raw), `"webtile-search"`) {
			t.Fatalf("cursor mcp.json missing webtile-search:\n%s", raw)
		}

		statuses := CheckHarnesses(context.Background(), h.env())
		var grokStatus HarnessStatus
		for _, st := range statuses {
			if st.Name == "grok" {
				grokStatus = st
			}
		}
		if !grokStatus.Installed || !grokStatus.Connected || grokStatus.Via != "cursor-json" {
			t.Fatalf("unexpected cursor-fallback status: %+v", grokStatus)
		}

		out.Reset()
		errOut.Reset()
		if code := Run(context.Background(), Options{Yes: true, Undo: true, Harness: "grok"}, h.env(), &out, &errOut); code != ExitOK {
			t.Fatalf("Undo cursor fallback via grok alias = %d: stderr=%s", code, errOut.String())
		}
		afterUndo, err := os.ReadFile(cursorPath) //nolint:gosec // test file
		if err != nil {
			t.Fatalf("read cursor mcp.json after undo: %v", err)
		}
		if strings.Contains(string(afterUndo), `"webtile-search"`) {
			t.Fatalf("undo left webtile-search in cursor mcp.json:\n%s", afterUndo)
		}
	})
}

// TestSetupOpencodeDualInstallContract verifies the shared active-vs-secondary opencode contract:
//   - Active 2.x + stale secondary 1.x succeeds (added, exit 0), skips debug config on 1.x, emits ANSI-free note.
//   - Active 1.x + secondary 2.x skips cleanly (exit 0, config untouched, never added).
//   - Active 2.x failing debug config (with ANSI stderr) or omitting server restores config and exits 1.
//   - Dual 2.x passes cleanly with zero post-apply warnings when both succeed, and warns without rollback when secondary fails.
//   - Snapshot/restore covers .opencode/opencode.json{,c} and relative XDG_CONFIG_HOME falls back to $HOME/.config/opencode.
func TestSetupOpencodeDualInstallContract(t *testing.T) {
	t.Parallel()

	mkBin := func(t *testing.T, p string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil { //nolint:gosec // test dir
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // test bin
			t.Fatal(err)
		}
	}

	t.Run("active 2.x plus stale secondary 1.x adds cleanly and emits non-fatal note without running debug config on 1.x", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "opencode")
		activeBin := h.onPath["opencode"]
		staleBin := filepath.Join(h.home, ".bun", "bin", "opencode")
		mkBin(t, staleBin)
		h.opencodeVersionFor = func(bin string) string {
			if bin == staleBin {
				return "1.14.28"
			}
			return "opencode v2.5.1"
		}
		h.opencodeRejects = func(bin string) string {
			if bin == staleBin {
				t.Errorf("stale secondary 1.x binary %s must never run debug config", bin)
				return "\x1b[91m\x1b[1mError: \x1b[0mInvalid input mcp.servers.type"
			}
			return ""
		}

		cfg := filepath.Join(h.home, ".config", "opencode", "opencode.json")
		if err := os.MkdirAll(filepath.Dir(cfg), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg, []byte(`{"provider":{}}`), 0o600); err != nil {
			t.Fatal(err)
		}

		var out, errOut bytes.Buffer
		code := Run(context.Background(), Options{Yes: true, Harness: "opencode", UpdateCheck: "off"}, h.env(), &out, &errOut)
		if code != ExitOK {
			t.Fatalf("code = %d, want 0; stdout=%s stderr=%s", code, out.String(), errOut.String())
		}
		stdout := out.String()
		if !strings.Contains(stdout, "opencode (opencode): added\n") {
			t.Fatalf("stdout missing added line:\n%s", stdout)
		}
		wantNote := "    note: older opencode 1.14.28 at " + staleBin + " cannot read opencode 2.x config (opencode v2.5.1 at " + activeBin + " is verified); upgrade or remove the older copy"
		if !strings.Contains(stdout, wantNote) {
			t.Fatalf("stdout missing expected note %q:\n%s", wantNote, stdout)
		}
		if strings.Contains(stdout+errOut.String(), "opencode opencode") {
			t.Fatalf("duplicate opencode prefix in output:\n%s", stdout+errOut.String())
		}
		if strings.Contains(stdout+errOut.String(), "\x1b") {
			t.Fatalf("ANSI escape leaked into output:\n%s", stdout+errOut.String())
		}
		if !h.isRegistered("opencode") {
			t.Fatalf("config was unexpectedly rolled back; file=%q", cfg)
		}
		sawStaleVersion := false
		for _, c := range h.cmds {
			if c.bin == staleBin {
				if slices.Equal(c.args, []string{"--version"}) {
					sawStaleVersion = true
				} else {
					t.Fatalf("stale 1.x binary ran unexpected args %v (only --version allowed)", c.args)
				}
			}
		}
		if !sawStaleVersion {
			t.Fatalf("expected stale 1.x binary to run --version; cmds=%+v", h.cmds)
		}
	})

	t.Run("active 1.x plus secondary 2.x skips cleanly with untouched config", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "opencode")
		activeBin := h.onPath["opencode"]
		newerBin := filepath.Join(h.home, ".opencode", "bin", "opencode")
		mkBin(t, newerBin)
		h.opencodeVersionFor = func(bin string) string {
			if bin == activeBin {
				return "1.14.28"
			}
			return "opencode v2.5.1"
		}

		cfg := filepath.Join(h.home, ".config", "opencode", "opencode.json")
		if err := os.MkdirAll(filepath.Dir(cfg), 0o700); err != nil {
			t.Fatal(err)
		}
		original := `{"provider":{}}`
		if err := os.WriteFile(cfg, []byte(original), 0o600); err != nil {
			t.Fatal(err)
		}

		var out, errOut bytes.Buffer
		code := Run(context.Background(), Options{Yes: true, Harness: "opencode", UpdateCheck: "off"}, h.env(), &out, &errOut)
		if code != ExitOK {
			t.Fatalf("code = %d, want 0; stdout=%s stderr=%s", code, out.String(), errOut.String())
		}
		stdout := out.String()
		if !strings.Contains(stdout, "opencode (opencode): skipped, opencode 1.14.28 is older than 2.3") {
			t.Fatalf("stdout missing skip line:\n%s", stdout)
		}
		if strings.Contains(stdout, "opencode (opencode): added") {
			t.Fatalf("must never print added when active binary is 1.x:\n%s", stdout)
		}
		got, err := os.ReadFile(cfg) //nolint:gosec // test file
		if err != nil || string(got) != original {
			t.Fatalf("config modified despite skip: %q err=%v", got, err)
		}
	})

	t.Run("active 2.x failing debug config with ANSI stderr restores config and exits 1", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "opencode")
		activeBin := h.onPath["opencode"]
		h.opencodeVersion = "opencode v2.5.1"
		h.opencodeRejects = func(bin string) string {
			if bin == activeBin {
				return "\x1b[91m\x1b[1mError: \x1b[0mConfig file is invalid\n\x1b[31mInvalid input mcp.servers.type\x1b[0m"
			}
			return ""
		}

		cfg := filepath.Join(h.home, ".config", "opencode", "opencode.json")
		if err := os.MkdirAll(filepath.Dir(cfg), 0o700); err != nil {
			t.Fatal(err)
		}
		original := `{"provider":{}}`
		if err := os.WriteFile(cfg, []byte(original), 0o600); err != nil {
			t.Fatal(err)
		}

		var out, errOut bytes.Buffer
		code := Run(context.Background(), Options{Yes: true, Harness: "opencode", UpdateCheck: "off"}, h.env(), &out, &errOut)
		if code != ExitFailure {
			t.Fatalf("code = %d, want %d; stdout=%s stderr=%s", code, ExitFailure, out.String(), errOut.String())
		}
		if strings.Contains(out.String(), "opencode (opencode): added") {
			t.Fatalf("must never print added on active verification failure:\n%s", out.String())
		}
		got, err := os.ReadFile(cfg) //nolint:gosec // test file
		if err != nil || string(got) != original {
			t.Fatalf("config after rollback = %q, %v; want %q", got, err, original)
		}
		all := out.String() + errOut.String()
		if strings.Contains(all, "\x1b") || strings.Contains(all, "[91m") {
			t.Fatalf("ANSI escape leaked into output:\n%s", all)
		}
		for _, want := range []string{"opencode v2.5.1", activeBin, "Invalid input mcp.servers.type", "restored the previous opencode config"} {
			if !strings.Contains(all, want) {
				t.Fatalf("output missing %q:\n%s", want, all)
			}
		}
	})

	t.Run("active 2.x omitting server from debug config restores config and exits 1", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "opencode")
		activeBin := h.onPath["opencode"]
		h.opencodeVersion = "opencode v2.5.1"
		h.opencodeOmitsServer = func(bin string) bool { return bin == activeBin }

		cfg := filepath.Join(h.home, ".config", "opencode", "opencode.json")
		if err := os.MkdirAll(filepath.Dir(cfg), 0o700); err != nil {
			t.Fatal(err)
		}
		original := `{"provider":{}}`
		if err := os.WriteFile(cfg, []byte(original), 0o600); err != nil {
			t.Fatal(err)
		}

		var out, errOut bytes.Buffer
		code := Run(context.Background(), Options{Yes: true, Harness: "opencode", UpdateCheck: "off"}, h.env(), &out, &errOut)
		if code != ExitFailure {
			t.Fatalf("code = %d, want %d; stdout=%s stderr=%s", code, ExitFailure, out.String(), errOut.String())
		}
		got, err := os.ReadFile(cfg) //nolint:gosec // test file
		if err != nil || string(got) != original {
			t.Fatalf("config after rollback = %q, %v; want %q", got, err, original)
		}
		if !strings.Contains(errOut.String(), "does not see webtile-search") {
			t.Fatalf("stderr missing omission message:\n%s", errOut.String())
		}
	})

	t.Run("dual 2.x both passing emits zero post-apply warnings", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "opencode")
		secondDir := filepath.Join(h.home, "alt-path")
		secondBin := filepath.Join(secondDir, "opencode")
		mkBin(t, secondBin)
		h.envVars["PATH"] = h.binDir + string(os.PathListSeparator) + secondDir
		h.opencodeVersion = "opencode v2.5.1"

		var out, errOut bytes.Buffer
		code := Run(context.Background(), Options{Yes: true, Harness: "opencode", UpdateCheck: "off"}, h.env(), &out, &errOut)
		if code != ExitOK {
			t.Fatalf("code = %d, want 0; stdout=%s stderr=%s", code, out.String(), errOut.String())
		}
		stdout := out.String()
		_, afterAdded, ok := strings.Cut(stdout, "opencode (opencode): added\n")
		if !ok {
			t.Fatalf("stdout missing added line:\n%s", stdout)
		}
		if strings.Contains(afterAdded, "    note:") {
			t.Fatalf("unexpected post-apply warning when both 2.x copies pass:\n%s", stdout)
		}
	})

	t.Run("dual 2.x secondary failing debug config emits ANSI-free note without rolling back", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "opencode")
		secondDir := filepath.Join(h.home, "alt-path")
		secondBin := filepath.Join(secondDir, "opencode")
		mkBin(t, secondBin)
		h.envVars["PATH"] = h.binDir + string(os.PathListSeparator) + secondDir
		h.opencodeVersion = "opencode v2.5.1"
		h.opencodeRejects = func(bin string) string {
			if bin == secondBin {
				return "\x1b[91m\x1b[1mError: \x1b[0msecondary config parse failure"
			}
			return ""
		}

		var out, errOut bytes.Buffer
		code := Run(context.Background(), Options{Yes: true, Harness: "opencode", UpdateCheck: "off"}, h.env(), &out, &errOut)
		if code != ExitOK {
			t.Fatalf("code = %d, want 0; stdout=%s stderr=%s", code, out.String(), errOut.String())
		}
		stdout := out.String()
		if !strings.Contains(stdout, "opencode (opencode): added\n") {
			t.Fatalf("stdout missing added line:\n%s", stdout)
		}
		if !strings.Contains(stdout, "    note: secondary opencode v2.5.1 at "+secondBin+" cannot read the opencode config (Error: secondary config parse failure)") {
			t.Fatalf("stdout missing secondary warning note:\n%s", stdout)
		}
		if strings.Contains(stdout+errOut.String(), "\x1b") {
			t.Fatalf("ANSI escape leaked into output:\n%s", stdout+errOut.String())
		}
		if !h.isRegistered("opencode") {
			t.Fatal("active opencode config was unexpectedly rolled back on secondary 2.x failure")
		}
	})

	t.Run("snapshot and restore cover nested .opencode/opencode.jsonc and relative XDG_CONFIG_HOME fallback", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "opencode")
		h.envVars["XDG_CONFIG_HOME"] = "relative/xdg"
		files := opencodeConfigFiles(h.env())
		wantBase := filepath.Join(h.home, ".config", "opencode")
		wantFiles := []string{
			filepath.Join(wantBase, "opencode.json"),
			filepath.Join(wantBase, "opencode.jsonc"),
			filepath.Join(wantBase, ".opencode", "opencode.json"),
			filepath.Join(wantBase, ".opencode", "opencode.jsonc"),
			filepath.Join(wantBase, "config.json"),
		}
		if !slices.Equal(files, wantFiles) {
			t.Fatalf("opencodeConfigFiles(relative XDG) = %v, want %v", files, wantFiles)
		}

		// Pre-existing .opencode/opencode.jsonc edited by active opencode is restored on active verification failure.
		nestedPath := filepath.Join(wantBase, ".opencode", "opencode.jsonc")
		if err := os.MkdirAll(filepath.Dir(nestedPath), 0o700); err != nil {
			t.Fatal(err)
		}
		original := "// user comment\n{\"provider\":{}}\n"
		if err := os.WriteFile(nestedPath, []byte(original), 0o600); err != nil {
			t.Fatal(err)
		}
		h.opencodeWritePath = nestedPath
		h.opencodeVersion = "opencode v2.5.1"
		h.opencodeOmitsServer = func(string) bool { return true }

		var out, errOut bytes.Buffer
		code := Run(context.Background(), Options{Yes: true, Harness: "opencode", UpdateCheck: "off"}, h.env(), &out, &errOut)
		if code != ExitFailure {
			t.Fatalf("code = %d, want %d; stdout=%s stderr=%s", code, ExitFailure, out.String(), errOut.String())
		}
		got, err := os.ReadFile(nestedPath) //nolint:gosec // test file
		if err != nil || string(got) != original {
			t.Fatalf("nested .opencode/opencode.jsonc not restored: got=%q err=%v want=%q", got, err, original)
		}

		// Absolute XDG_CONFIG_HOME is honored directly.
		absXDG := filepath.Join(h.home, "custom-xdg")
		h.envVars["XDG_CONFIG_HOME"] = absXDG
		absFiles := opencodeConfigFiles(h.env())
		if absFiles[0] != filepath.Join(absXDG, "opencode", "opencode.json") ||
			absFiles[2] != filepath.Join(absXDG, "opencode", ".opencode", "opencode.json") {
			t.Fatalf("opencodeConfigFiles(abs XDG) = %v", absFiles)
		}
	})
}

func TestStripANSIAndRelayedCLIOutput(t *testing.T) {
	t.Parallel()

	raw := "\x1b[91m\x1b[1mError: \x1b[0mConfig file is invalid\n\x1b[33mInvalid input\x1b[0m \x1b]8;;https://example.com\x07docs\x1b]8;;\x07"
	got := stripANSI(raw)
	want := "Error: Config file is invalid\nInvalid input docs"
	if got != want {
		t.Fatalf("stripANSI() = %q, want %q", got, want)
	}

	res := CommandResult{
		Stderr:   "\x1b[91m\x1b[1mError: \x1b[0mfailed to add server\n",
		ExitCode: 1,
	}
	errMsg := res.describe("opencode exited with status 1").Error()
	if strings.Contains(errMsg, "\x1b") || strings.Contains(errMsg, "[91m") {
		t.Fatalf("describe() leaked ANSI escape codes: %q", errMsg)
	}
	if !strings.Contains(errMsg, "Error: failed to add server") {
		t.Fatalf("describe() missing clean error text: %q", errMsg)
	}

	fl := firstLines("\x1b[91m\x1b[1mError: \x1b[0mConfig file is invalid\n\x1b[31mInvalid input mcp.servers.type\x1b[0m\nignored third line", 2)
	if strings.Contains(fl, "\x1b") || strings.Contains(fl, "[91m") {
		t.Fatalf("firstLines() leaked ANSI escape codes: %q", fl)
	}
	if fl != "Error: Config file is invalid; Invalid input mcp.servers.type" {
		t.Fatalf("firstLines() = %q", fl)
	}

	ansiJSON := CommandResult{
		Stdout: "\x1b[0m[{\"info\":{\"mcp\":{\"servers\":{\"webtile-search\":{\"type\":\"local\"}}}}}]\x1b[0m\n",
	}
	found, err := opencodeListsServer(ansiJSON)
	if err != nil || !found {
		t.Fatalf("opencodeListsServer(ANSI) = (%v, %v), want (true, nil)", found, err)
	}
}

func TestSetupPiAdapterExposurePolicy(t *testing.T) {
	t.Parallel()

	writePiSettings := func(t *testing.T, dir, content string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("adapter present defaults to --exposure direct without touching mcp-adapter.json and undo stays clean", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "pi")
		piDir := filepath.Join(h.home, ".pi", "agent")
		writePiSettings(t, piDir, `{"packages":["npm:pi-mcp-adapter@7.0.1"]}`)
		adapterFile := filepath.Join(piDir, "mcp-adapter.json")
		adapterOrig := "{\n  \"settings\": {\n    \"directTools\": false\n  }\n}\n"
		if err := os.WriteFile(adapterFile, []byte(adapterOrig), 0o600); err != nil {
			t.Fatal(err)
		}

		// Dry-run shows --exposure direct.
		var dryOut, dryErr bytes.Buffer
		if code := Run(context.Background(), Options{DryRun: true, Harness: "pi"}, h.env(), &dryOut, &dryErr); code != ExitOK {
			t.Fatalf("dry-run code = %d, stderr=%s", code, dryErr.String())
		}
		if !strings.Contains(dryOut.String(), "--exposure direct") {
			t.Fatalf("dry-run missing --exposure direct:\n%s", dryOut.String())
		}

		// Apply registers with --exposure direct.
		var out, errOut bytes.Buffer
		if code := Run(context.Background(), Options{Yes: true, Harness: "pi", UpdateCheck: "off"}, h.env(), &out, &errOut); code != ExitOK {
			t.Fatalf("apply code = %d, stdout=%s stderr=%s", code, out.String(), errOut.String())
		}
		if len(h.cmds) != 1 || flagValue(h.cmds[0].args, "--exposure") != "direct" {
			t.Fatalf("expected pi mcp add with --exposure direct, got cmds=%+v", h.cmds)
		}
		gotAdapter, err := os.ReadFile(adapterFile) //nolint:gosec // test file
		if err != nil || string(gotAdapter) != adapterOrig {
			t.Fatalf("mcp-adapter.json was modified: got=%q err=%v", gotAdapter, err)
		}

		// Re-run is idempotent (no commands run) and scan suppresses false shadowed warning.
		h.cmds = nil
		out.Reset()
		if code := Run(context.Background(), Options{Yes: true, Harness: "pi", UpdateCheck: "off"}, h.env(), &out, &errOut); code != ExitOK {
			t.Fatalf("rerun code = %d, stderr=%s", code, errOut.String())
		}
		if len(h.cmds) != 0 || !strings.Contains(out.String(), "Pi (pi): already added, not touched") {
			t.Fatalf("expected idempotent rerun, cmds=%+v stdout=%s", h.cmds, out.String())
		}
		if piH := Scan(h.env()).Harness("pi"); piH == nil || !piH.PiMCPAdapterInstalled || len(reportedFindings(piH)) != 0 {
			t.Fatalf("expected PiMCPAdapterInstalled=true and 0 warn/error findings after direct setup, got %+v", piH)
		}

		// Undo removes server cleanly and leaves mcp-adapter.json intact.
		out.Reset()
		if code := Run(context.Background(), Options{Yes: true, Undo: true, Harness: "pi"}, h.env(), &out, &errOut); code != ExitOK {
			t.Fatalf("undo code = %d, stderr=%s", code, errOut.String())
		}
		if h.isRegistered("pi") {
			t.Fatal("undo left webtile-search registered in Pi")
		}
		gotAdapter, err = os.ReadFile(adapterFile) //nolint:gosec // test file
		if err != nil || string(gotAdapter) != adapterOrig {
			t.Fatalf("undo touched mcp-adapter.json: got=%q err=%v", gotAdapter, err)
		}
	})

	t.Run("adapter absent or excluded omits --exposure", func(t *testing.T) {
		t.Parallel()
		for _, settings := range []string{"", `{"packages":["-npm:pi-mcp-adapter@7.0.1"]}`} {
			h := newFakeHost(t, "pi")
			if settings != "" {
				writePiSettings(t, filepath.Join(h.home, ".pi", "agent"), settings)
			}
			var out, errOut bytes.Buffer
			if code := Run(context.Background(), Options{Yes: true, Harness: "pi", UpdateCheck: "off"}, h.env(), &out, &errOut); code != ExitOK {
				t.Fatalf("settings=%q code=%d stderr=%s", settings, code, errOut.String())
			}
			if len(h.cmds) != 1 || slices.Contains(h.cmds[0].args, "--exposure") {
				t.Fatalf("settings=%q unexpectedly passed --exposure: %+v", settings, h.cmds)
			}
		}
	})

	t.Run("explicit --pi-exposure always overrides adapter default and updates existing entries on rerun", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "pi")
		customPi := filepath.Join(h.home, "custom-pi")
		h.envVars["PI_CODING_AGENT_DIR"] = customPi
		writePiSettings(t, customPi, `{"packages":["npm:pi-mcp-adapter@7.0.1"]}`)

		// Explicit codemode overrides adapter direct default.
		var out, errOut bytes.Buffer
		if code := Run(context.Background(), Options{Yes: true, Harness: "pi", PiExposure: "codemode", UpdateCheck: "off"}, h.env(), &out, &errOut); code != ExitOK {
			t.Fatalf("explicit codemode code = %d stderr=%s", code, errOut.String())
		}
		if len(h.cmds) != 1 || flagValue(h.cmds[0].args, "--exposure") != "codemode" {
			t.Fatalf("expected --exposure codemode, got %+v", h.cmds)
		}

		// Re-run without --pi-exposure must NOT clobber explicit codemode choice.
		h.cmds = nil
		out.Reset()
		if code := Run(context.Background(), Options{Yes: true, Harness: "pi", UpdateCheck: "off"}, h.env(), &out, &errOut); code != ExitOK {
			t.Fatalf("rerun without flag code = %d stderr=%s", code, errOut.String())
		}
		if len(h.cmds) != 0 || !strings.Contains(out.String(), "already added, not touched") {
			t.Fatalf("rerun without flag clobbered explicit codemode choice: cmds=%+v stdout=%s", h.cmds, out.String())
		}

		// Explicit --pi-exposure deferred updates existing codemode entry cleanly.
		out.Reset()
		if code := Run(context.Background(), Options{Yes: true, Harness: "pi", PiExposure: "deferred", UpdateCheck: "off"}, h.env(), &out, &errOut); code != ExitOK {
			t.Fatalf("rerun with --pi-exposure deferred code = %d stderr=%s", code, errOut.String())
		}
		if len(h.cmds) != 1 || flagValue(h.cmds[0].args, "--exposure") != "deferred" {
			t.Fatalf("expected update with --exposure deferred, got %+v", h.cmds)
		}
		if !strings.Contains(out.String(), "changing Pi exposure from codemode to deferred") || !strings.Contains(out.String(), "Pi (pi): updated") {
			t.Fatalf("unexpected update output:\n%s", out.String())
		}
	})

	t.Run("rerun without --pi-exposure upgrades legacy omitted exposure entry once when adapter is present", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "pi")
		piDir := filepath.Join(h.home, ".pi", "agent")
		writePiSettings(t, piDir, `{"packages":["npm:pi-mcp-adapter@7.0.1"]}`)
		h.writePiEntryAt(filepath.Join(piDir, "mcp.json"), h.exePath, "")

		var out, errOut bytes.Buffer
		if code := Run(context.Background(), Options{Yes: true, Harness: "pi", UpdateCheck: "off"}, h.env(), &out, &errOut); code != ExitOK {
			t.Fatalf("upgrade code = %d stderr=%s", code, errOut.String())
		}
		if len(h.cmds) != 1 || flagValue(h.cmds[0].args, "--exposure") != "direct" {
			t.Fatalf("expected upgrade to --exposure direct, got %+v", h.cmds)
		}
		if !strings.Contains(out.String(), "setting Pi exposure to direct for pi-mcp-adapter") || !strings.Contains(out.String(), "Pi (pi): updated") {
			t.Fatalf("unexpected upgrade output:\n%s", out.String())
		}
	})
}
