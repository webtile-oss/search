package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	dir  string
	bin  string
	args []string
}

type fakeHost struct {
	t               *testing.T
	home            string
	configDir       string
	cacheDir        string
	cwd             string
	exePath         string
	onPath          map[string]string
	envVars         map[string]string
	now             time.Time
	euid            int
	registered      map[string]bool
	opencodeVersion string
	// opencodeRejects, when set, makes "debug config" of the opencode at bin fail with its message.
	opencodeRejects func(bin string) string
	terminalInput   *string
	cmds            []recordedCmd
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
		exePath:         exePath,
		onPath:          map[string]string{"webtile-search": exePath},
		envVars:         map[string]string{},
		now:             time.Date(2026, 12, 10, 6, 0, 0, 0, time.UTC),
		euid:            1000,
		registered:      map[string]bool{},
		opencodeVersion: "2.3.1",
	}
	for _, tool := range tools {
		if tool == "cursor" {
			if err := os.MkdirAll(filepath.Join(home, ".cursor"), 0o700); err != nil {
				t.Fatal(err)
			}
			continue
		}
		h.onPath[tool] = filepath.Join(binDir, tool)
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

func (h *fakeHost) runCommand(_ context.Context, dir, bin string, args []string) (CommandResult, error) {
	h.cmds = append(h.cmds, recordedCmd{dir: dir, bin: bin, args: append([]string(nil), args...)})
	tool := filepath.Base(bin)
	switch tool {
	case "claude":
		if slices.Equal(args, []string{"mcp", "get", "webtile-search"}) {
			if h.registered["claude"] {
				return CommandResult{Stdout: "webtile-search:\n  Scope: User config\n"}, nil
			}
			return CommandResult{ExitCode: 1, Stderr: `No MCP server named "webtile-search"`}, nil
		}
		if len(args) >= 2 && args[0] == "mcp" && args[1] == "add" {
			h.registered["claude"] = true
			return CommandResult{}, nil
		}
		if len(args) >= 2 && args[0] == "mcp" && args[1] == "remove" {
			h.registered["claude"] = false
			return CommandResult{}, nil
		}
	case "agy":
		if slices.Equal(args, []string{"mcp", "list"}) {
			if h.registered["agy"] {
				return CommandResult{Stdout: "NAME            TYPE   STATUS   COMMAND/URL\nwebtile-search  stdio  enabled  webtile-search mcp\n"}, nil
			}
			return CommandResult{Stdout: "No MCP servers configured.\n"}, nil
		}
		if len(args) >= 2 && args[0] == "mcp" && args[1] == "add" {
			h.registered["agy"] = true
			return CommandResult{Stdout: `Added MCP server "webtile-search" (stdio)` + "\n"}, nil
		}
		if len(args) >= 2 && args[0] == "mcp" && args[1] == "remove" {
			h.registered["agy"] = false
			return CommandResult{Stdout: `Removed MCP server "webtile-search"` + "\n"}, nil
		}
	case "codex":
		if slices.Equal(args, []string{"mcp", "list", "--json"}) {
			list := make([]map[string]string, 0, 1)
			if h.registered["codex"] {
				list = append(list, map[string]string{"name": "webtile-search"})
			}
			b, _ := json.Marshal(list)
			return CommandResult{Stdout: string(b)}, nil
		}
		if len(args) >= 2 && args[0] == "mcp" && args[1] == "add" {
			h.registered["codex"] = true
			return CommandResult{}, nil
		}
		if len(args) >= 2 && args[0] == "mcp" && args[1] == "remove" {
			h.registered["codex"] = false
			return CommandResult{}, nil
		}
	case "grok":
		if slices.Equal(args, []string{"mcp", "list", "--json"}) {
			list := make([]map[string]string, 0, 1)
			if h.registered["grok"] {
				list = append(list, map[string]string{"name": "webtile-search"})
			}
			b, _ := json.Marshal(list)
			return CommandResult{Stdout: string(b)}, nil
		}
		if len(args) >= 2 && args[0] == "mcp" && args[1] == "add" {
			h.registered["grok"] = true
			return CommandResult{}, nil
		}
		if len(args) >= 2 && args[0] == "mcp" && args[1] == "remove" {
			h.registered["grok"] = false
			return CommandResult{}, nil
		}
	case "pi":
		if slices.Equal(args, []string{"mcp", "list", "--json"}) {
			list := make([]map[string]string, 0, 1)
			if h.registered["pi"] {
				list = append(list, map[string]string{"name": "webtile-search", "scope": "global"})
			}
			b, _ := json.Marshal(map[string]any{"servers": list})
			return CommandResult{Stdout: string(b)}, nil
		}
		if len(args) >= 2 && args[0] == "mcp" && args[1] == "add" {
			h.registered["pi"] = true
			return CommandResult{}, nil
		}
		if len(args) >= 2 && args[0] == "mcp" && args[1] == "remove" {
			h.registered["pi"] = false
			return CommandResult{}, nil
		}
	case "opencode":
		if slices.Equal(args, []string{"--version"}) {
			return CommandResult{Stdout: h.opencodeVersion + "\n"}, nil
		}
		if slices.Equal(args, []string{"debug", "config", "--standalone"}) || slices.Equal(args, []string{"debug", "config"}) {
			if h.opencodeRejects != nil {
				if msg := h.opencodeRejects(bin); msg != "" {
					return CommandResult{ExitCode: 1, Stderr: msg}, nil
				}
			}
			if h.registered["opencode"] {
				return CommandResult{Stdout: `[{"type":"document","path":"x","info":{"mcp":{"servers":{"webtile-search":{"type":"local","command":["webtile-search","mcp"]}}}}}]`}, nil
			}
			return CommandResult{Stdout: `[{"type":"directory","path":"x"}]`}, nil
		}
		if len(args) >= 2 && args[0] == "mcp" && args[1] == "add" {
			h.registered["opencode"] = true
			cfg := filepath.Join(h.home, ".config", "opencode", "opencode.json")
			if err := os.MkdirAll(filepath.Dir(cfg), 0o700); err != nil {
				return CommandResult{}, err
			}
			if err := os.WriteFile(cfg, []byte(`{"mcp":{"servers":{"webtile-search":{"type":"local","command":["webtile-search","mcp"]}}}}`), 0o600); err != nil {
				return CommandResult{}, err
			}
			return CommandResult{}, nil
		}
	}
	return CommandResult{ExitCode: 1, Stderr: "unexpected command"}, nil
}

func TestSetupYesDoesNotEnableUpdateCheck_D6(t *testing.T) {
	t.Parallel()
	h := newFakeHost(t, "claude", "agy", "codex", "cursor", "pi", "opencode")
	var out, errOut bytes.Buffer

	code := Run(context.Background(), Options{Yes: true}, h.env(), &out, &errOut)
	if code != ExitOK {
		t.Fatalf("Run = %d, stderr=%s\nstdout=%s", code, errOut.String(), out.String())
	}

	// D6: update-check.json must NOT be created with mode="on".
	ucPath := updatecheck.SettingPathIn(h.configDir)
	mode, _, err := updatecheck.ResolveMode("", ucPath)
	if err != nil {
		t.Fatal(err)
	}
	if mode != updatecheck.ModeOff {
		t.Fatalf("update-check mode after --yes = %q, want off (D6)", mode)
	}

	for _, name := range []string{"claude", "agy", "codex", "pi", "opencode"} {
		if !h.registered[name] {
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

func TestSetupExplicitUpdateCheckAndInteractivePrompt_D6(t *testing.T) {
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

	// 2. Interactive TTY answering "y" to tools and "" (default) to update-check keeps mode="off"!
	h2 := newFakeHost(t, "claude")
	answers := "y\n\n"
	h2.terminalInput = &answers
	var out2, err2 bytes.Buffer
	if code := Run(context.Background(), Options{Harness: "claude"}, h2.env(), &out2, &err2); code != ExitOK {
		t.Fatalf("Run interactive default = %d: %s", code, err2.String())
	}
	st2, found, err := updatecheck.ReadState(updatecheck.SettingPathIn(h2.configDir))
	if err != nil || !found || st2.Mode != updatecheck.ModeOff {
		t.Fatalf("expected mode=off on empty enter, got found=%v st=%+v err=%v", found, st2, err)
	}

	// 3. Interactive TTY answering "y" to tools and "y" to update-check sets mode="on".
	h3 := newFakeHost(t, "claude")
	answersYes := "y\ny\n"
	h3.terminalInput = &answersYes
	var out3, err3 bytes.Buffer
	if code := Run(context.Background(), Options{Harness: "claude"}, h3.env(), &out3, &err3); code != ExitOK {
		t.Fatalf("Run interactive y = %d: %s", code, err3.String())
	}
	st3, found, err := updatecheck.ReadState(updatecheck.SettingPathIn(h3.configDir))
	if err != nil || !found || st3.Mode != updatecheck.ModeOn {
		t.Fatalf("expected mode=on on explicit y, got found=%v st=%+v err=%v", found, st3, err)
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
	if h.registered["claude"] {
		t.Fatal("claude still registered after undo")
	}
	if _, err := os.Stat(foreignSkill); err != nil {
		t.Fatalf("undo deleted foreign skill: %v", err)
	}
}

func TestCleanChildEnv(t *testing.T) {
	t.Parallel()
	in := []string{"PATH=/usr/bin", "WEBTILE_SEARCH_AUTH_TOKEN=secret", "webtile_foo=bar", "HOME=/home/u"}
	got := cleanChildEnv(in)
	if slices.Contains(got, "WEBTILE_SEARCH_AUTH_TOKEN=secret") || slices.Contains(got, "webtile_foo=bar") {
		t.Fatalf("WEBTILE_* leaked in cleanChildEnv: %v", got)
	}
	if len(got) != 2 {
		t.Fatalf("cleanChildEnv = %v", got)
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
		if !h.registered["grok"] {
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
		if h.registered["grok"] {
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

// TestSetupOpencodeRestoresConfigWhenAnotherCopyRejectsIt covers a machine with opencode 2 on PATH and an older
// opencode 1 elsewhere that rejects mcp.servers: setup must restore the previous config and report which copy failed.
func TestSetupOpencodeRestoresConfigWhenAnotherCopyRejectsIt(t *testing.T) {
	t.Parallel()
	h := newFakeHost(t, "opencode")
	oldCopy := filepath.Join(h.home, ".opencode", "bin", "opencode")
	if err := os.MkdirAll(filepath.Dir(oldCopy), 0o755); err != nil { //nolint:gosec // test dir
		t.Fatal(err)
	}
	if err := os.WriteFile(oldCopy, []byte("fake"), 0o755); err != nil { //nolint:gosec // test bin
		t.Fatal(err)
	}
	cfg := filepath.Join(h.home, ".config", "opencode", "opencode.json")
	if err := os.MkdirAll(filepath.Dir(cfg), 0o700); err != nil {
		t.Fatal(err)
	}
	original := `{"provider":{}}`
	if err := os.WriteFile(cfg, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	h.opencodeRejects = func(bin string) string {
		if bin == oldCopy {
			return "Error: Config file at " + cfg + " is invalid\nInvalid input mcp.servers.type"
		}
		return ""
	}

	var out, errOut bytes.Buffer
	code := Run(context.Background(), Options{Yes: true, Harness: "opencode"}, h.env(), &out, &errOut)
	if code == ExitOK {
		t.Fatalf("setup must fail when a copy of opencode cannot read the config; stdout=%s", out.String())
	}
	got, err := os.ReadFile(cfg) //nolint:gosec // test file
	if err != nil || string(got) != original {
		t.Fatalf("config after rollback = %q, %v; want the original %q", got, err, original)
	}
	all := out.String() + errOut.String()
	for _, want := range []string{oldCopy, "Invalid input mcp.servers.type", "restored the previous opencode config"} {
		if !strings.Contains(all, want) {
			t.Fatalf("output is missing %q:\n%s", want, all)
		}
	}
}

// TestCheckHarnessesMarksRejectedOpencodeConfigBroken checks that doctor's harness check fails, not warns, when an
// installed copy of opencode rejects the config that holds the server.
func TestCheckHarnessesMarksRejectedOpencodeConfigBroken(t *testing.T) {
	t.Parallel()
	h := newFakeHost(t, "opencode")
	h.registered["opencode"] = true
	oldCopy := filepath.Join(h.home, ".opencode", "bin", "opencode")
	if err := os.MkdirAll(filepath.Dir(oldCopy), 0o755); err != nil { //nolint:gosec // test dir
		t.Fatal(err)
	}
	if err := os.WriteFile(oldCopy, []byte("fake"), 0o755); err != nil { //nolint:gosec // test bin
		t.Fatal(err)
	}
	h.opencodeRejects = func(bin string) string {
		if bin == oldCopy {
			return "Invalid input mcp.servers.type"
		}
		return ""
	}
	for _, st := range CheckHarnesses(context.Background(), h.env()) {
		if st.Name != "opencode" {
			continue
		}
		if !st.Broken || !strings.Contains(st.Detail, oldCopy) {
			t.Fatalf("opencode status = %+v, want broken naming %s", st, oldCopy)
		}
		return
	}
	t.Fatal("no opencode status")
}
