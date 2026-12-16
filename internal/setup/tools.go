package setup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/webtile-oss/search/internal/brand"
)

// setupTool describes how setup connects one agent tool. setup runs the tool's own commands to add or remove the server
// and does not edit the tool's configuration, except for the Cursor file that Grok Build reads when the grok command is
// not installed, and the env_vars line of the Codex entry. The state of the tool comes from the harness scan.
type setupTool struct {
	// name is the --harness value that selects the tool.
	name string
	// aliases lists additional accepted --harness names that map to this tool.
	aliases []string
	label   string
	// bin is the executable that the tool puts on PATH.
	bin      string
	skillDir string
	// addArgs returns the arguments that register the webtile-search server, with command as the server command.
	addArgs func(command string) []string
	// removeArgs remove the webtile-search server. Nil means the tool has no remove command.
	removeArgs []string
	// manualRemove is the instruction printed when the tool has no remove command.
	manualRemove string
	// gate returns why the tool at bin cannot take the server yet, or "" when it can. It runs only before an add:
	// inspecting the tool's state never runs it. Nil means no gate.
	gate func(ctx context.Context, env Env, dir, bin string) (string, error)
	// addedText is a line of the add command's output that says the server is already in the managed scope. The add then
	// counts as already added.
	addedText string
	// missingText is a line of the remove command's output that says the server is not in the managed scope. The remove
	// then counts as not added.
	missingText string
	// repair marks a tool whose add replaces an existing entry in place, or whose entry setup can remove and add again. A
	// registered entry whose command cannot be started is then registered again, instead of being left as "already added".
	repair bool
	// removeFirst marks a tool whose add fails for an existing entry, so a repair removes the entry first.
	removeFirst bool
	// forwardEnv marks a tool that starts MCP servers with a scrubbed environment unless the entry lists the variables to
	// pass on (Codex's env_vars). setup adds the runtime, data and credential variable names to the entry.
	forwardEnv bool
	// cursorFallback connects the tool through the Cursor configuration file when bin is not installed.
	cursorFallback bool
	next           string
	// verifiedAdd snapshots the global config files before "add", checks the result afterwards with every copy
	// of the tool on the machine, and restores the files when one of them cannot read it.
	verifiedAdd bool
}

func (t setupTool) matches(name string) bool {
	return t.name == name || slices.Contains(t.aliases, name)
}

// scopeNote says what setup does about an existing server in scopes. It is "" when scopes is empty.
func scopeNote(scopes []string) string {
	if len(scopes) == 0 {
		return ""
	}
	return setupServerName + " is also in " + strings.Join(scopes, " and ") + " scope, which setup leaves alone"
}

// piMCPDescription is the one-line server summary registered with Pi so codemode and deferred
// modes describe webtile-search on Turn 1 before the server finishes connecting.
const piMCPDescription = "Search web and primary-source verticals (code, packages, papers, docs, discussions) with 3-state verdicts."

var setupTools = []setupTool{
	{
		name:     "claude",
		label:    "Claude Code (claude)",
		bin:      "claude",
		skillDir: claudeSkillsDir,
		addArgs: func(command string) []string {
			return []string{"mcp", "add", "--scope", "user", setupServerName, "--", command, setupMCPArg}
		},
		removeArgs:  []string{"mcp", "remove", "--scope", "user", setupServerName},
		addedText:   "already exists in user config",
		missingText: fmt.Sprintf(`No MCP server named %q in user scope`, setupServerName),
		repair:      true,
		removeFirst: true,
		next:        "restart Claude Code",
	},
	{
		name:     "agy",
		aliases:  []string{"antigravity"},
		label:    "Antigravity (agy)",
		bin:      "agy",
		skillDir: agySkillsDir,
		addArgs: func(command string) []string {
			return []string{"mcp", "add", setupServerName, "--", command, setupMCPArg}
		},
		removeArgs:  []string{"mcp", "remove", setupServerName},
		missingText: fmt.Sprintf(`MCP server %q not found`, setupServerName),
		repair:      true,
		next:        "start a new Antigravity session",
	},
	{
		name:     "codex",
		label:    "Codex CLI (codex)",
		bin:      "codex",
		skillDir: codexSkillsDir,
		addArgs: func(command string) []string {
			return []string{"mcp", "add", setupServerName, "--", command, setupMCPArg}
		},
		removeArgs:  []string{"mcp", "remove", setupServerName},
		missingText: fmt.Sprintf("No MCP server named '%s' found", setupServerName),
		repair:      true,
		forwardEnv:  true,
		next:        "start a new Codex session",
	},
	{
		name:     "grok",
		aliases:  []string{"cursor"},
		label:    "Grok Build / Cursor (grok, ~/.cursor/mcp.json)",
		bin:      "grok",
		skillDir: agentsSkillsDir,
		addArgs: func(command string) []string {
			return []string{"mcp", "add", setupServerName, "--", command, setupMCPArg}
		},
		removeArgs:     []string{"mcp", "remove", setupServerName},
		cursorFallback: true,
		next:           "restart Grok Build / Cursor",
	},
	{
		name:     "pi",
		label:    "Pi (pi)",
		bin:      "pi",
		skillDir: piSkillsDir,
		addArgs: func(command string) []string {
			return []string{"mcp", "add", setupServerName, "--description", piMCPDescription, "--", command, setupMCPArg}
		},
		removeArgs:  []string{"mcp", "remove", setupServerName},
		missingText: fmt.Sprintf(`No global MCP server named %q`, setupServerName),
		repair:      true,
		next:        "run /reload in each open Pi session",
	},
	{
		name:     "opencode",
		label:    "opencode (opencode)",
		bin:      "opencode",
		skillDir: agentsSkillsDir,
		addArgs: func(command string) []string {
			return []string{"mcp", "add", setupServerName, "--global", "--", command, setupMCPArg}
		},
		manualRemove: fmt.Sprintf(`delete the %q key from the "servers" object under "mcp" in ~/.config/opencode/opencode.json (or opencode.jsonc, whichever holds it); opencode has no remove command`, setupServerName),
		gate:         opencodeGate,
		next:         "restart opencode",
		verifiedAdd:  true,
	},
}

// piAddArgsWithExposure returns the "pi mcp add" arguments with --description and an optional --exposure mode.
func piAddArgsWithExposure(command, exposure string) []string {
	args := []string{"mcp", "add", setupServerName, "--description", piMCPDescription}
	if exposure != "" {
		args = append(args, "--exposure", exposure)
	}
	return append(args, "--", command, setupMCPArg)
}

func defaultRunCommand(ctx context.Context, dir, bin string, args, environ []string) (CommandResult, error) {
	if dir == "" {
		return CommandResult{}, errors.New("no folder to run " + bin + " in")
	}
	runCtx, cancel := context.WithTimeout(ctx, setupToolTimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, bin, args...) //nolint:gosec // bin resolved via LookPath; args from fixed harness templates.
	cmd.Dir = dir
	cmd.Env = environ
	cmd.WaitDelay = setupWaitDelay
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	res := CommandResult{Stdout: stdout.String(), Stderr: stderr.String()}
	if ctx.Err() != nil {
		return res, fmt.Errorf("%s was interrupted: %w", bin, ctx.Err())
	}
	if runCtx.Err() != nil {
		return res, fmt.Errorf("%s did not answer within %s: %w", bin, setupToolTimeout, runCtx.Err())
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		res.ExitCode = exitErr.ExitCode()
		return res, nil
	}
	if err != nil {
		return res, err
	}
	return res, nil
}

const (
	opencodeMinMajor = 2
	opencodeMinMinor = 3
)

var versionPattern = regexp.MustCompile(`(\d+)\.(\d+)`)

func opencodeGate(ctx context.Context, env Env, dir, bin string) (string, error) {
	res, err := env.runCommand(ctx, dir, bin, []string{"--version"})
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		return "", res.describe("opencode --version failed")
	}
	ver := strings.TrimSpace(stripANSI(res.Stdout))
	match := versionPattern.FindStringSubmatch(ver)
	if match == nil {
		return fmt.Sprintf("could not read the opencode version from %q", ver), nil
	}
	major, errMajor := strconv.Atoi(match[1])
	minor, errMinor := strconv.Atoi(match[2])
	if errMajor != nil || errMinor != nil {
		return fmt.Sprintf("could not read the opencode version from %q", ver), nil //nolint:nilerr // human-readable skip reason.
	}
	if major < opencodeMinMajor || (major == opencodeMinMajor && minor < opencodeMinMinor) {
		return fmt.Sprintf("%s is older than %d.%d; upgrade it with opencode upgrade and run %s setup again", formatOpencodeLabel(ver), opencodeMinMajor, opencodeMinMinor, brand.BinaryName), nil
	}
	return "", nil
}
