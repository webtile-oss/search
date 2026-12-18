package setup

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/webtile-oss/search/internal/agentskill"
	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/harnesscan"
)

func runSetup(t *testing.T, h *fakeHost, opts Options) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = Run(context.Background(), opts, h.env(), &out, &errOut)
	return code, out.String(), errOut.String()
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func commandVerbs(cmds []recordedCmd) []string {
	var out []string
	for _, c := range cmds {
		verb := strings.Join(c.args, " ")
		if len(c.args) >= 2 {
			verb = c.args[0] + " " + c.args[1]
		}
		out = append(out, filepath.Base(c.bin)+" "+verb)
	}
	return out
}

// TestSetupInspectionRunsNoToolCommand checks that a plan, a dry run, an undo and doctor's harness check read the state
// of every tool from its configuration files: no tool is started to ask, so no MCP server and no daemon starts either.
func TestSetupInspectionRunsNoToolCommand(t *testing.T) {
	t.Parallel()
	t.Run("re-run of a finished setup", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "claude", "agy", "codex", "pi", "opencode")
		if code, _, stderr := runSetup(t, h, Options{Yes: true}); code != ExitOK {
			t.Fatalf("first run = %d: %s", code, stderr)
		}
		h.cmds = nil
		code, stdout, stderr := runSetup(t, h, Options{Yes: true})
		if code != ExitOK {
			t.Fatalf("second run = %d: %s", code, stderr)
		}
		if len(h.cmds) != 0 {
			t.Fatalf("a re-run started tools: %v", commandVerbs(h.cmds))
		}
		if !strings.Contains(stdout, "Claude Code (claude): already added, not touched") {
			t.Fatalf("stdout:\n%s", stdout)
		}
	})
	t.Run("dry run, dry undo and doctor", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "claude", "codex", "pi")
		if code, _, stderr := runSetup(t, h, Options{Yes: true}); code != ExitOK {
			t.Fatalf("setup = %d: %s", code, stderr)
		}
		h.cmds = nil
		for _, opts := range []Options{{DryRun: true}, {DryRun: true, Undo: true}} {
			if code, _, stderr := runSetup(t, h, opts); code != ExitOK {
				t.Fatalf("%+v = %d: %s", opts, code, stderr)
			}
		}
		_ = CheckHarnesses(context.Background(), h.env())
		_, _ = InspectHarnesses(h.env())
		if len(h.cmds) != 0 {
			t.Fatalf("inspection started tools: %v", commandVerbs(h.cmds))
		}
	})
	t.Run("undo of tools that were never set up", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "claude", "codex", "pi", "opencode")
		code, stdout, stderr := runSetup(t, h, Options{Yes: true, Undo: true})
		if code != ExitOK {
			t.Fatalf("undo = %d: %s", code, stderr)
		}
		if len(h.cmds) != 0 {
			t.Fatalf("an undo with nothing to remove started tools: %v", commandVerbs(h.cmds))
		}
		if !strings.Contains(stdout, "nothing to change") {
			t.Fatalf("stdout:\n%s", stdout)
		}
	})
	t.Run("undo runs only the remove command", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "claude", "codex", "pi")
		for _, tool := range []string{"claude", "codex", "pi"} {
			h.writeEntry(tool, h.exePath)
		}
		if code, _, stderr := runSetup(t, h, Options{Yes: true, Undo: true}); code != ExitOK {
			t.Fatalf("undo = %d: %s", code, stderr)
		}
		want := []string{"claude mcp remove", "codex mcp remove", "pi mcp remove"}
		if got := commandVerbs(h.cmds); !slices.Equal(got, want) {
			t.Fatalf("undo ran %v, want %v", got, want)
		}
		for _, tool := range []string{"claude", "codex", "pi"} {
			if h.isRegistered(tool) {
				t.Errorf("%s is still registered after undo", tool)
			}
		}
	})
}

// TestSetupUndoWithOpencodeOneDoesNotFail covers an opencode 1 release, which has no "debug config --standalone": undo
// and doctor read the configuration files, run no opencode command, and exit 0 whether or not the server was registered.
func TestSetupUndoWithOpencodeOneDoesNotFail(t *testing.T) {
	t.Parallel()
	for _, registered := range []bool{false, true} {
		name := "never registered"
		if registered {
			name = "registered in the opencode 1 format"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newFakeHost(t, "opencode")
			h.opencodeVersion = "1.3.17"
			if registered {
				writeTestFile(t, h.entryFile("opencode"), `{"mcp":{"webtile-search":{"type":"local","command":["`+h.exePath+`","mcp"]}}}`)
			}
			for _, opts := range []Options{
				{Undo: true, Yes: true, Harness: "opencode"},
				{Undo: true, Yes: true, Harness: "all"},
				{Undo: true, DryRun: true},
			} {
				code, stdout, stderr := runSetup(t, h, opts)
				if code != ExitOK {
					t.Fatalf("%+v = %d: stdout=%s stderr=%s", opts, code, stdout, stderr)
				}
			}
			for _, st := range CheckHarnesses(context.Background(), h.env()) {
				if st.Name == "opencode" && (st.Err != nil || st.Broken) {
					t.Fatalf("doctor's opencode check failed on opencode 1: %+v", st)
				}
			}
			if len(h.cmds) != 0 {
				t.Fatalf("undo ran opencode commands: %v", commandVerbs(h.cmds))
			}
		})
	}
}

// TestSetupOpencodeVersionGateRunsAtApplyTime checks that the version of opencode is read only just before an add, never
// while planning, and that a registered opencode is never started.
func TestSetupOpencodeVersionGateRunsAtApplyTime(t *testing.T) {
	t.Parallel()
	t.Run("already registered: no command", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "opencode")
		h.writeEntry("opencode", h.exePath)
		code, stdout, stderr := runSetup(t, h, Options{Yes: true, Harness: "opencode"})
		if code != ExitOK {
			t.Fatalf("setup = %d: %s", code, stderr)
		}
		if len(h.cmds) != 0 {
			t.Fatalf("an already registered opencode ran commands: %v", commandVerbs(h.cmds))
		}
		if !strings.Contains(stdout, "opencode (opencode): already added, not touched") {
			t.Fatalf("stdout:\n%s", stdout)
		}
	})
	t.Run("old version: skipped at apply time with the command to run by hand", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "opencode")
		h.opencodeVersion = "1.3.17"
		code, stdout, stderr := runSetup(t, h, Options{Yes: true, Harness: "opencode"})
		if code != ExitOK {
			t.Fatalf("setup = %d: stdout=%s stderr=%s", code, stdout, stderr)
		}
		if got := commandVerbs(h.cmds); !slices.Equal(got, []string{"opencode --version"}) {
			t.Fatalf("commands = %v, want only the version check", got)
		}
		if !strings.Contains(stdout, "opencode (opencode): skipped, opencode 1.3.17 is older than 2.3") || !strings.Contains(stdout, "or add it by hand with: opencode mcp add") {
			t.Fatalf("stdout:\n%s", stdout)
		}
		if h.isRegistered("opencode") {
			t.Fatal("setup registered the server with an opencode that is too old")
		}
	})
	t.Run("dry run runs nothing", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "opencode")
		h.opencodeVersion = "1.3.17"
		if code, _, stderr := runSetup(t, h, Options{DryRun: true, Harness: "opencode"}); code != ExitOK {
			t.Fatalf("dry run = %d: %s", code, stderr)
		}
		if len(h.cmds) != 0 {
			t.Fatalf("a dry run ran %v", commandVerbs(h.cmds))
		}
	})
}

func TestSetupChildEnvironmentDropsWebtileVariables(t *testing.T) {
	t.Parallel()
	h := newFakeHost(t, "claude")
	h.envVars["WEBTILE_SEARCH_AUTH_TOKEN"] = "SENTINEL-SECRET-TOKEN"
	h.envVars["WEBTILE_SEARCH_BRAVE_API_KEY"] = "SENTINEL-KEY"
	h.envVars["webtile_scrape_key"] = "SENTINEL-LOWER"
	h.envVars["KEEP_ME"] = "kept"
	if code, _, stderr := runSetup(t, h, Options{Yes: true, Harness: "claude"}); code != ExitOK {
		t.Fatalf("setup = %d: %s", code, stderr)
	}
	if len(h.cmds) != 1 {
		t.Fatalf("commands = %v, want one add", commandVerbs(h.cmds))
	}
	dump := strings.Join(h.cmds[0].environ, "\n")
	for _, leaked := range []string{"WEBTILE_SEARCH_AUTH_TOKEN", "WEBTILE_SEARCH_BRAVE_API_KEY", "SENTINEL"} {
		if strings.Contains(dump, leaked) {
			t.Fatalf("the tool received %q:\n%s", leaked, dump)
		}
	}
	if !strings.Contains(dump, "KEEP_ME=kept") {
		t.Fatalf("the tool lost its ordinary environment:\n%s", dump)
	}
}

func TestSetupChildEnv(t *testing.T) {
	t.Parallel()
	const cwd = "/work/project"
	tests := []struct {
		name    string
		environ []string
		goos    string
		want    []string
	}{
		{
			name:    "drops every WEBTILE variable whatever its case",
			environ: []string{"HOME=/h", "WEBTILE_SEARCH_AUTH_TOKEN=x", "Webtile_Focus_Key=y", "WEBTILE_=z", "WEBTILEX=keep"},
			goos:    "linux",
			want:    []string{"HOME=/h", "WEBTILEX=keep"},
		},
		{
			name:    "resolves relative configuration folders against the caller's folder",
			environ: []string{"CLAUDE_CONFIG_DIR=./cfg", "PI_CODING_AGENT_DIR=pi", "CODEX_HOME=../codex"},
			goos:    "linux",
			want:    []string{"CLAUDE_CONFIG_DIR=/work/project/cfg", "PI_CODING_AGENT_DIR=/work/project/pi", "CODEX_HOME=/work/codex"},
		},
		{
			name:    "leaves absolute and empty configuration folders",
			environ: []string{"CLAUDE_CONFIG_DIR=/abs/cfg", "CODEX_HOME="},
			goos:    "linux",
			want:    []string{"CLAUDE_CONFIG_DIR=/abs/cfg", "CODEX_HOME="},
		},
		{
			name:    "macOS appends the usual tool folders behind the caller's PATH",
			environ: []string{"PATH=/usr/bin:/bin"},
			goos:    "darwin",
			want:    []string{"PATH=/usr/bin:/bin:/opt/homebrew/bin:/usr/local/bin:/home/u/.local/bin"},
		},
		{
			name:    "macOS does not repeat a folder that PATH holds",
			environ: []string{"PATH=/opt/homebrew/bin:/usr/bin"},
			goos:    "darwin",
			want:    []string{"PATH=/opt/homebrew/bin:/usr/bin:/usr/local/bin:/home/u/.local/bin"},
		},
		{
			name:    "macOS without PATH gets a minimal one",
			environ: []string{"HOME=/home/u"},
			goos:    "darwin",
			want:    []string{"HOME=/home/u", "PATH=/usr/bin:/bin:/opt/homebrew/bin:/usr/local/bin:/home/u/.local/bin"},
		},
		{
			name:    "Linux leaves PATH alone",
			environ: []string{"PATH=/usr/bin"},
			goos:    "linux",
			want:    []string{"PATH=/usr/bin"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := setupChildEnv(tt.environ, cwd, "/home/u", tt.goos); !slices.Equal(got, tt.want) {
				t.Fatalf("setupChildEnv() = %q, want %q", got, tt.want)
			}
		})
	}
	if got := setupChildEnv([]string{"CODEX_HOME=rel"}, "", "", "linux"); !slices.Equal(got, []string{"CODEX_HOME=rel"}) {
		t.Fatalf("a relative value with an unknown folder = %q", got)
	}
}

func TestSetupCommandsOnMacOSRegisterAnAbsoluteLink(t *testing.T) {
	t.Parallel()
	t.Run("PATH resolves the bare name: register the link, keep the bare name in the skill", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t)
		realExe := filepath.Join(h.home, "Cellar", "webtile-search", "0.1.2", "bin", "webtile-search")
		writeTestFile(t, realExe, "fake")
		if err := os.Chmod(realExe, 0o755); err != nil { //nolint:gosec // G302: a fake binary must be executable.
			t.Fatal(err)
		}
		link := filepath.Join(h.binDir, "webtile-search-link", "webtile-search")
		if err := os.MkdirAll(filepath.Dir(link), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realExe, link); err != nil {
			t.Fatal(err)
		}
		h.exePath = realExe
		h.onPath["webtile-search"] = link
		h.goos = "darwin"
		h.envVars["PATH"] = filepath.Dir(link)
		env := h.env()
		env.Argv0 = "webtile-search"
		registered, skill, err := setupCommands(env)
		if err != nil {
			t.Fatal(err)
		}
		if registered != link || skill != setupBareCommand {
			t.Fatalf("setupCommands() = %q, %q; want the link %q and the bare name", registered, skill, link)
		}
	})
	t.Run("Linux registers the bare name", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t)
		h.goos = "linux"
		registered, skill, err := setupCommands(h.env())
		if err != nil || registered != setupBareCommand || skill != setupBareCommand {
			t.Fatalf("setupCommands() = %q, %q, %v", registered, skill, err)
		}
	})
	t.Run("a link in a per-user folder is found even when the binary was started by its real path", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t)
		link := filepath.Join(h.home, ".local", "bin", "webtile-search")
		if err := os.MkdirAll(filepath.Dir(link), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(h.exePath, link); err != nil {
			t.Fatal(err)
		}
		h.goos = "darwin"
		delete(h.onPath, "webtile-search")
		env := h.env()
		env.Argv0 = filepath.Join(h.home, "Cellar", "webtile-search", "bin", "webtile-search")
		registered, _, err := setupCommands(env)
		if err != nil || registered != link {
			t.Fatalf("setupCommands() = %q, %v; want the link %q, not the real path %q", registered, err, link, h.exePath)
		}
	})
	t.Run("a real run on macOS registers the absolute path and says why", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "claude")
		h.goos = "darwin"
		code, stdout, stderr := runSetup(t, h, Options{Yes: true, Harness: "claude"})
		if code != ExitOK {
			t.Fatalf("setup = %d: %s", code, stderr)
		}
		for _, want := range []string{
			"command: " + h.exePath + " (absolute path: a tool started from the macOS desktop has no shell PATH",
			"claude mcp add --scope user webtile-search -- " + h.exePath + " mcp",
		} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("stdout lacks %q:\n%s", want, stdout)
			}
		}
	})
}

func TestSetupReplacesARegisteredEntryThatCannotStart(t *testing.T) {
	t.Parallel()
	t.Run("claude removes then adds", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "claude")
		h.writeEntry("claude", "/nonexistent/webtile-search")
		code, stdout, stderr := runSetup(t, h, Options{Yes: true, Harness: "claude"})
		if code != ExitOK {
			t.Fatalf("setup = %d: %s", code, stderr)
		}
		if got := commandVerbs(h.cmds); !slices.Equal(got, []string{"claude mcp remove", "claude mcp add"}) {
			t.Fatalf("commands = %v, want a remove and then an add", got)
		}
		for _, want := range []string{"Claude Code (claude): update (the registered entry is replaced: its command /nonexistent/webtile-search does not exist)", "Claude Code (claude): updated"} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("stdout lacks %q:\n%s", want, stdout)
			}
		}
		if user := Scan(h.env()).Harness("claude").User(); user == nil || user.Command != setupBareCommand || user.CommandState != harnesscan.CommandBareOnPath {
			t.Fatalf("the entry after the repair = %+v, want the bare command that PATH resolves", user)
		}
	})
	t.Run("pi adds in place", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "pi")
		h.writeEntry("pi", "/nonexistent/webtile-search")
		if code, _, stderr := runSetup(t, h, Options{Yes: true, Harness: "pi"}); code != ExitOK {
			t.Fatalf("setup = %d: %s", code, stderr)
		}
		if got := commandVerbs(h.cmds); !slices.Equal(got, []string{"pi mcp add"}) {
			t.Fatalf("commands = %v, want one add", got)
		}
	})
	t.Run("a bare name on macOS is replaced by the absolute path", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "agy")
		h.goos = "darwin"
		h.writeEntry("agy", "webtile-search")
		_, stdout, _ := runSetup(t, h, Options{Harness: "agy"})
		if !strings.Contains(stdout, "Antigravity (agy): update (the registered entry is replaced: its command webtile-search is a bare name, which a tool started from the macOS desktop cannot resolve)") {
			t.Fatalf("stdout:\n%s", stdout)
		}
	})
	t.Run("an entry that works is left alone", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "claude")
		h.writeEntry("claude", h.exePath)
		_, stdout, _ := runSetup(t, h, Options{Yes: true, Harness: "claude"})
		if len(h.cmds) != 0 {
			t.Fatalf("commands = %v", commandVerbs(h.cmds))
		}
		if !strings.Contains(stdout, "Claude Code (claude): already added, not touched") {
			t.Fatalf("stdout:\n%s", stdout)
		}
	})
	t.Run("an entry that the user switched off stays off", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "claude")
		writeTestFile(t, h.entryFile("claude"), `{"mcpServers":{"webtile-search":{"command":"/nonexistent/webtile-search","disabled":true}}}`)
		_, stdout, _ := runSetup(t, h, Options{Yes: true, Harness: "claude"})
		if len(h.cmds) != 0 {
			t.Fatalf("setup changed a switched-off entry: %v", commandVerbs(h.cmds))
		}
		if !strings.Contains(stdout, "Claude Code (claude): already added, not touched") || !strings.Contains(stdout, "switched off") {
			t.Fatalf("stdout:\n%s", stdout)
		}
	})
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // G304: the test's own file.
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestSetupMakesCodexPassTheRuntimeFoldersAndCredentialNamesOn(t *testing.T) {
	t.Parallel()
	names := codexForwardedEnv()
	list := `env_vars = ["` + strings.Join(names, `", "`) + `"]`
	t.Run("the list holds the runtime folders and the credential variable names, never a value", func(t *testing.T) {
		t.Parallel()
		for _, want := range []string{"XDG_RUNTIME_DIR", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_CONFIG_HOME", "WEBTILE_SEARCH_BRAVE_API_KEY", "WEBTILE_SEARCH_EXA_API_KEY", "WEBTILE_SEARCH_GITHUB_TOKEN", "WEBTILE_SEARCH_SEARXNG_URL"} {
			if !slices.Contains(names, want) {
				t.Errorf("codexForwardedEnv() lacks %s: %v", want, names)
			}
		}
		for _, name := range config.CredentialEnvVars() {
			if !slices.Contains(names, name) {
				t.Errorf("codexForwardedEnv() lacks the credential variable %s", name)
			}
		}
		if slices.Contains(names, "WEBTILE_SEARCH_AUTH_TOKEN") {
			t.Error("the daemon's own auth token must not be passed to a harness")
		}
	})
	t.Run("a fresh add", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "codex")
		h.envVars["WEBTILE_SEARCH_BRAVE_API_KEY"] = "SENTINEL-VALUE"
		code, _, stderr := runSetup(t, h, Options{Yes: true, Harness: "codex"})
		if code != ExitOK {
			t.Fatalf("setup = %d: %s", code, stderr)
		}
		got := readTestFile(t, h.entryFile("codex"))
		want := "[mcp_servers.webtile-search]\ncommand = \"webtile-search\"\nargs = [\"mcp\"]\n" + list + "\n"
		if got != want {
			t.Fatalf("config.toml =\n%s\nwant\n%s", got, want)
		}
		if strings.Contains(got, "SENTINEL-VALUE") {
			t.Fatal("a credential value reached the Codex configuration")
		}
		entry := Scan(h.env()).Harness("codex").User()
		if entry == nil || !slices.Equal(entry.ForwardedEnv, names) {
			t.Fatalf("the scan does not see the forwarded names: %+v", entry)
		}
	})
	t.Run("an entry that lacks them is updated and a second run changes nothing", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "codex")
		writeTestFile(t, h.entryFile("codex"), "model = \"x\"\n# keep this comment\n[mcp_servers.webtile-search]\ncommand = \""+h.exePath+"\"\nargs = [\"mcp\"]\n\n[mcp_servers.webtile-search.env]\nFOO = \"bar\"\n\n[other]\nkey = 1\n")
		code, stdout, stderr := runSetup(t, h, Options{Yes: true, Harness: "codex"})
		if code != ExitOK {
			t.Fatalf("setup = %d: %s", code, stderr)
		}
		if len(h.cmds) != 0 {
			t.Fatalf("commands = %v, want only the file edit", commandVerbs(h.cmds))
		}
		if !strings.Contains(stdout, "Codex CLI (codex): updated") {
			t.Fatalf("stdout:\n%s", stdout)
		}
		want := "model = \"x\"\n# keep this comment\n[mcp_servers.webtile-search]\ncommand = \"" + h.exePath + "\"\nargs = [\"mcp\"]\n" + list + "\n\n[mcp_servers.webtile-search.env]\nFOO = \"bar\"\n\n[other]\nkey = 1\n"
		if got := readTestFile(t, h.entryFile("codex")); got != want {
			t.Fatalf("config.toml =\n%s\nwant\n%s", got, want)
		}
		_, stdout, _ = runSetup(t, h, Options{Yes: true, Harness: "codex"})
		if !strings.Contains(stdout, "Codex CLI (codex): already added, not touched") {
			t.Fatalf("a second run:\n%s", stdout)
		}
	})
	t.Run("a mode of 0600 is kept", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "codex")
		writeTestFile(t, h.entryFile("codex"), "[mcp_servers.webtile-search]\ncommand = \""+h.exePath+"\"\n")
		if code, _, stderr := runSetup(t, h, Options{Yes: true, Harness: "codex"}); code != ExitOK {
			t.Fatalf("setup = %d: %s", code, stderr)
		}
		info, err := os.Stat(h.entryFile("codex"))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("mode = %v, %v; want 0600", info.Mode(), err)
		}
	})
	t.Run("a symbolic link to the configuration stays a link and the file it points to is edited", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "codex")
		target := filepath.Join(h.home, "dotfiles", "codex", "config.toml")
		writeTestFile(t, target, "[mcp_servers.webtile-search]\ncommand = \""+h.exePath+"\"\n")
		if err := os.Chmod(target, 0o640); err != nil { //nolint:gosec // G302: the test checks that the mode is kept.
			t.Fatal(err)
		}
		link := h.entryFile("codex")
		if err := os.MkdirAll(filepath.Dir(link), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if code, _, stderr := runSetup(t, h, Options{Yes: true, Harness: "codex"}); code != ExitOK {
			t.Fatalf("setup = %d: %s", code, stderr)
		}
		info, err := os.Lstat(link)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("config.toml is no longer a symbolic link: %v, %v", info, err)
		}
		if dest, err := os.Readlink(link); err != nil || dest != target {
			t.Fatalf("the link points to %q, %v; want %q", dest, err, target)
		}
		if got := readTestFile(t, target); !strings.Contains(got, list) {
			t.Fatalf("the file behind the link was not edited:\n%s", got)
		}
		if info, err := os.Stat(target); err != nil || info.Mode().Perm() != 0o640 {
			t.Fatalf("mode of the target = %v, %v; want 0640", info.Mode(), err)
		}
		entries, _ := os.ReadDir(filepath.Dir(target))
		if len(entries) != 1 {
			t.Fatalf("the edit left a temporary file next to the target: %v", entries)
		}
	})
}

func TestWithCodexEnvVars(t *testing.T) {
	t.Parallel()
	names := []string{"A", "B"}
	const line = `env_vars = ["A", "B"]`
	tests := []struct {
		name   string
		in     string
		want   string
		wantOK bool
	}{
		{name: "after args", in: "[mcp_servers.k]\ncommand = \"x\"\nargs = [\"mcp\"]\n", want: "[mcp_servers.k]\ncommand = \"x\"\nargs = [\"mcp\"]\n" + line + "\n", wantOK: true},
		{name: "replaces a one-line list", in: "[mcp_servers.k]\ncommand = \"x\"\nenv_vars = [\"OLD\"] # keep\nargs = []\n", want: "[mcp_servers.k]\ncommand = \"x\"\n" + line + "\nargs = []\n", wantOK: true},
		{name: "before the sub-table and the next table", in: "[a]\nx = 1\n[mcp_servers.k]\ncommand = \"x\"\n\n[mcp_servers.k.env]\nF = \"1\"\n[b]\ny = 2\n", want: "[a]\nx = 1\n[mcp_servers.k]\ncommand = \"x\"\n" + line + "\n\n[mcp_servers.k.env]\nF = \"1\"\n[b]\ny = 2\n", wantOK: true},
		{name: "quoted key", in: "[mcp_servers.\"k\"]\ncommand = \"x\"\n", want: "[mcp_servers.\"k\"]\ncommand = \"x\"\n" + line + "\n", wantOK: true},
		{name: "header with a comment", in: "[mcp_servers.k] # mine\ncommand = \"x\"\n", want: "[mcp_servers.k] # mine\ncommand = \"x\"\n" + line + "\n", wantOK: true},
		{name: "table without keys", in: "[mcp_servers.k]\n", want: "[mcp_servers.k]\n" + line + "\n", wantOK: true},
		{name: "comments after the last key stay after it", in: "[mcp_servers.k]\ncommand = \"x\"\n# note\n", want: "[mcp_servers.k]\ncommand = \"x\"\n" + line + "\n# note\n", wantOK: true},
		{name: "other servers are not touched", in: "[mcp_servers.other]\ncommand = \"o\"\n[mcp_servers.k]\ncommand = \"x\"\n", want: "[mcp_servers.other]\ncommand = \"o\"\n[mcp_servers.k]\ncommand = \"x\"\n" + line + "\n", wantOK: true},
		{name: "missing table", in: "[mcp_servers.other]\ncommand = \"o\"\n", want: "[mcp_servers.other]\ncommand = \"o\"\n"},
		{name: "a list that spans lines is not rewritten", in: "[mcp_servers.k]\nenv_vars = [\n  \"OLD\",\n]\n", want: "[mcp_servers.k]\nenv_vars = [\n  \"OLD\",\n]\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := withCodexEnvVars(tt.in, "k", names)
			if ok != tt.wantOK || got != tt.want {
				t.Fatalf("withCodexEnvVars() = %q, %v\nwant %q, %v", got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

func TestEditCodexEnvVarsRefusesWhatItCannotEdit(t *testing.T) {
	t.Parallel()
	h := newFakeHost(t)
	path := filepath.Join(h.home, "config.toml")
	const content = "[mcp_servers.webtile-search]\nenv_vars = [\n  \"OLD\",\n]\n"
	writeTestFile(t, path, content)
	err := editCodexEnvVars(path, codexForwardedEnv(), h.env().scanEnv())
	if err == nil || !strings.Contains(err.Error(), "by hand") {
		t.Fatalf("editCodexEnvVars() = %v, want an error that says to edit by hand", err)
	}
	if got := readTestFile(t, path); got != content {
		t.Fatalf("the file was changed: %q", got)
	}
	if err := editCodexEnvVars(filepath.Join(h.home, "missing.toml"), codexForwardedEnv(), h.env().scanEnv()); err == nil {
		t.Fatal("editCodexEnvVars() on a missing file succeeded")
	}
	dangling := filepath.Join(h.home, "dangling.toml")
	if err := os.Symlink(filepath.Join(h.home, "nowhere.toml"), dangling); err != nil {
		t.Fatal(err)
	}
	if err := editCodexEnvVars(dangling, codexForwardedEnv(), h.env().scanEnv()); err == nil {
		t.Fatal("editCodexEnvVars() on a dangling symlink succeeded")
	}
	if info, err := os.Lstat(dangling); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("dangling symlink was altered: %v, %v", info, err)
	}
	if _, err := os.Stat(filepath.Join(h.home, "nowhere.toml")); !os.IsNotExist(err) {
		t.Fatalf("dangling symlink target was created: %v", err)
	}
}

func skillPathIn(base string, rel ...string) string {
	return filepath.Join(append([]string{base}, append(rel, agentskill.SkillName, agentskill.FileName)...)...)
}

func TestSetupSkillForCodexFollowsCodexHome(t *testing.T) {
	t.Parallel()
	t.Run("an absolute CODEX_HOME", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "codex")
		codexHome := filepath.Join(h.home, "custom-codex")
		if err := os.MkdirAll(codexHome, 0o750); err != nil {
			t.Fatal(err)
		}
		h.envVars["CODEX_HOME"] = codexHome
		code, stdout, stderr := runSetup(t, h, Options{Yes: true, Harness: "codex"})
		if code != ExitOK {
			t.Fatalf("setup = %d: %s", code, stderr)
		}
		skill := skillPathIn(codexHome, "skills")
		if data, err := os.ReadFile(skill); err != nil || !agentskill.IsManaged(data) { //nolint:gosec // G304: the test's own file.
			t.Fatalf("no managed skill at %s: %v\n%s", skill, err, stdout)
		}
		if _, err := os.Stat(h.entryFile("codex")); err != nil || filepath.Dir(h.entryFile("codex")) != codexHome {
			t.Fatalf("the MCP entry is not under CODEX_HOME: %v", err)
		}
		if _, err := os.Stat(filepath.Join(h.home, ".codex")); !os.IsNotExist(err) {
			t.Fatalf("setup wrote under ~/.codex although CODEX_HOME is set: %v", err)
		}
		if code, _, stderr := runSetup(t, h, Options{Yes: true, Undo: true, Harness: "codex"}); code != ExitOK {
			t.Fatalf("undo = %d: %s", code, stderr)
		}
		if _, err := os.Stat(skill); !os.IsNotExist(err) {
			t.Fatalf("undo left the skill in CODEX_HOME: %v", err)
		}
	})
	t.Run("a relative CODEX_HOME resolves against the caller's folder, for the skill and for the tool", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "codex")
		h.envVars["CODEX_HOME"] = "./rel-codex"
		resolved := filepath.Join(h.cwd, "rel-codex")
		if err := os.MkdirAll(resolved, 0o750); err != nil {
			t.Fatal(err)
		}
		// The fake add writes where the tool is told to, which is the child environment's folder.
		h.envVars["CODEX_HOME"] = "./rel-codex"
		code, stdout, stderr := runSetup(t, h, Options{Yes: true, Harness: "codex"})
		if code != ExitOK {
			t.Fatalf("setup = %d: %s", code, stderr)
		}
		if _, err := os.ReadFile(skillPathIn(resolved, "skills")); err != nil { //nolint:gosec // G304: the test's own file.
			t.Fatalf("no skill under the resolved CODEX_HOME: %v\n%s", err, stdout)
		}
		if _, err := os.Stat(filepath.Join(h.home, ".codex")); !os.IsNotExist(err) {
			t.Fatalf("setup wrote under ~/.codex: %v", err)
		}
		if !strings.Contains(stdout, "relative path") {
			t.Fatalf("setup did not warn about the relative CODEX_HOME:\n%s", stdout)
		}
		childHome := ""
		for _, kv := range h.cmds[0].environ {
			if v, ok := strings.CutPrefix(kv, "CODEX_HOME="); ok {
				childHome = v
			}
		}
		if childHome != resolved {
			t.Fatalf("the tool got CODEX_HOME=%q, want %q", childHome, resolved)
		}
	})
	t.Run("without CODEX_HOME the skill stays in ~/.codex/skills", func(t *testing.T) {
		t.Parallel()
		h := newFakeHost(t, "codex")
		if code, _, stderr := runSetup(t, h, Options{Yes: true, Harness: "codex"}); code != ExitOK {
			t.Fatalf("setup = %d: %s", code, stderr)
		}
		if _, err := os.ReadFile(skillPathIn(h.home, ".codex", "skills")); err != nil { //nolint:gosec // G304: the test's own file.
			t.Fatalf("no skill in ~/.codex/skills: %v", err)
		}
	})
}

func TestSetupSkillFileIsReadableByOthers(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no permission bits: a chmod to 0644 leaves Stat reporting 0666, so the POSIX mode checks do not apply")
	}
	h := newFakeHost(t, "claude")
	if code, _, stderr := runSetup(t, h, Options{Yes: true, Harness: "claude"}); code != ExitOK {
		t.Fatalf("setup = %d: %s", code, stderr)
	}
	path := skillPathIn(h.home, ".claude", "skills")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("SKILL.md mode = %v, %v; want 0644", info.Mode(), err)
	}

	// A skill that an earlier release wrote with mode 0600 is brought to 0644, and a file at 0644 is left alone.
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	_, stdout, _ := runSetup(t, h, Options{Yes: true, Harness: "claude", DryRun: true})
	if !strings.Contains(stdout, "mode 0600 becomes 0644") {
		t.Fatalf("a dry run does not announce the mode change:\n%s", stdout)
	}
	if code, _, stderr := runSetup(t, h, Options{Yes: true, Harness: "claude"}); code != ExitOK {
		t.Fatalf("second setup = %d: %s", code, stderr)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("SKILL.md mode after the re-run = %v, %v; want 0644", info.Mode(), err)
	}
	_, stdout, _ = runSetup(t, h, Options{Yes: true, Harness: "claude"})
	if !strings.Contains(stdout, "up to date") {
		t.Fatalf("a skill at 0644 is not up to date:\n%s", stdout)
	}
}

func TestSetupNotesReportWhatTheScanFound(t *testing.T) {
	t.Parallel()
	h := newFakeHost(t, "pi")
	h.writePiEntryAt(h.entryFile("pi"), h.exePath, "direct")
	writeTestFile(t, filepath.Join(h.home, ".pi", "agent", "settings.json"), `{"packages":["npm:pi-mcp-adapter@3.2.0"]}`)
	_, stdout, _ := runSetup(t, h, Options{Harness: "pi", Yes: true, DryRun: false})
	if !strings.Contains(stdout, "Pi (pi): already added, not touched\n    note: the pi-mcp-adapter package is installed") {
		t.Fatalf("stdout does not carry the pi-mcp-adapter warning under the plan line:\n%s", stdout)
	}
}

func TestSetupSeesAToolOutsidePATHOnMacOS(t *testing.T) {
	t.Parallel()
	h := newFakeHost(t)
	bin := filepath.Join(h.home, ".local", "bin", "claude")
	writeTestFile(t, bin, "#!/bin/sh\n")
	if err := os.Chmod(bin, 0o755); err != nil { //nolint:gosec // G302: a fake tool must be executable.
		t.Fatal(err)
	}
	h.goos = "darwin"
	hs := Scan(h.env()).Harness("claude")
	if hs == nil || !hs.Installed || toolBinary(hs) != bin {
		t.Fatalf("claude = %+v, want it found at %s", hs, bin)
	}
	// setup then runs the tool by that absolute path, with the macOS tool folders on its PATH.
	code, _, stderr := runSetup(t, h, Options{Yes: true, Harness: "claude"})
	if code != ExitOK {
		t.Fatalf("setup = %d: %s", code, stderr)
	}
	if len(h.cmds) != 1 || h.cmds[0].bin != bin {
		t.Fatalf("commands = %+v, want one add run through %s", h.cmds, bin)
	}
}

// TestSetupSkippedToolGetsNoConfiguration checks that a tool that is not installed gets no MCP entry and no skill.
func TestSetupSkippedToolGetsNoConfiguration(t *testing.T) {
	t.Parallel()
	h := newFakeHost(t)
	code, stdout, stderr := runSetup(t, h, Options{Yes: true})
	if code != ExitOK {
		t.Fatalf("setup = %d: %s", code, stderr)
	}
	if !strings.Contains(stdout, "Claude Code (claude): skipped, claude is not on PATH") {
		t.Fatalf("stdout:\n%s", stdout)
	}
	entries, err := os.ReadDir(h.home)
	if err != nil || len(entries) != 0 {
		t.Fatalf("setup wrote into HOME for tools that are not installed: %v, %v", entries, err)
	}
	if len(h.cmds) != 0 {
		t.Fatalf("commands = %v", commandVerbs(h.cmds))
	}
}

func TestCheckHarnessesReportsWhatTheScanFound(t *testing.T) {
	t.Parallel()
	h := newFakeHost(t, "claude", "agy", "codex", "pi")
	h.writeEntry("claude", "/nonexistent/webtile-search")
	writeTestFile(t, h.entryFile("agy"), `{"mcpServers":{"webtile-search":{"command":"`+h.exePath+`","disabled":true}}}`)
	h.writeEntry("codex", h.exePath)
	byName := map[string]HarnessStatus{}
	for _, st := range CheckHarnesses(context.Background(), h.env()) {
		byName[st.Name] = st
	}
	if st := byName["claude"]; !st.Broken || st.Connected || !strings.Contains(st.Detail, "cannot start") {
		t.Errorf("claude with a missing command = %+v, want broken and not connected", st)
	}
	if st := byName["agy"]; st.Broken || st.Connected || !strings.Contains(st.Detail, "switched off") {
		t.Errorf("agy switched off = %+v, want not broken, not connected and a note that it is switched off", st)
	}
	if st := byName["codex"]; !st.Connected || st.Broken {
		t.Errorf("codex = %+v, want connected", st)
	}
	if st := byName["pi"]; st.Connected || st.Detail != "not connected" {
		t.Errorf("pi without an entry = %+v", st)
	}
	if st := byName["opencode"]; st.Installed || st.Detail != "not installed" {
		t.Errorf("opencode that is not installed = %+v", st)
	}
	found := false
	for _, f := range byName["claude"].Findings {
		found = found || f.Code == harnesscan.CodeCommandMissing
	}
	if !found {
		t.Errorf("claude findings = %+v, want %s", byName["claude"].Findings, harnesscan.CodeCommandMissing)
	}
}
