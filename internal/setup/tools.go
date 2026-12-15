package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/webtile-oss/search/internal/brand"
)

type setupTool struct {
	name           string
	aliases        []string
	label          string
	bin            string
	skillDir       string
	addArgs        func(command string) []string
	checkArgs      []string
	present        func(res CommandResult) (setupPresence, error)
	listName       string
	removeArgs     []string
	manualRemove   string
	gate           func(ctx context.Context, env Env, dir, bin string) (string, error)
	addedText      string
	missingText    string
	folderScope    string
	cursorFallback bool
	next           string
	// verifiedAdd snapshots the global config files before "add", checks the result afterwards with every copy
	// of the tool on the machine, and restores the files when one of them cannot read it.
	verifiedAdd bool
}

func (t setupTool) matches(name string) bool {
	return t.name == name || slices.Contains(t.aliases, name)
}

type setupPresence struct {
	registered bool
	otherScope string
}

func scopeNote(scope string) string {
	if scope == "" {
		return ""
	}
	return setupServerName + " is also in " + scope + " scope, which setup leaves alone"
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
		checkArgs:   []string{"mcp", "get", setupServerName},
		present:     claudePresent,
		listName:    setupServerName + " entry",
		removeArgs:  []string{"mcp", "remove", "--scope", "user", setupServerName},
		addedText:   "already exists in user config",
		missingText: fmt.Sprintf(`No MCP server named %q in user scope`, setupServerName),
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
		checkArgs:   []string{"mcp", "list"},
		present:     agyPresent,
		listName:    "server list",
		removeArgs:  []string{"mcp", "remove", setupServerName},
		missingText: fmt.Sprintf(`MCP server %q not found`, setupServerName),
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
		checkArgs:   []string{"mcp", "list", "--json"},
		present:     jsonPresent,
		listName:    "server list",
		removeArgs:  []string{"mcp", "remove", setupServerName},
		missingText: fmt.Sprintf("No MCP server named '%s' found", setupServerName),
		folderScope: "project",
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
		checkArgs:      []string{"mcp", "list", "--json"},
		present:        jsonPresent,
		listName:       "server list",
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
		checkArgs:   []string{"mcp", "list", "--json"},
		present:     piPresent,
		listName:    "server list",
		removeArgs:  []string{"mcp", "remove", setupServerName},
		missingText: fmt.Sprintf(`No global MCP server named %q`, setupServerName),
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
		// "opencode mcp list" can miss a server that was just added; the parsed config is reliable.
		checkArgs:    opencodeConfigArgs(opencodeMinMajor),
		present:      opencodePresent,
		listName:     "config",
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

// agyPresent parses "agy mcp list" table output ("NAME TYPE STATUS COMMAND/URL" or "No MCP servers configured.").
func agyPresent(res CommandResult) (setupPresence, error) {
	if res.ExitCode != 0 {
		return setupPresence{}, res.describe("the server list failed")
	}
	for line := range strings.SplitSeq(res.Stdout, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "No MCP servers") || strings.HasPrefix(trimmed, "NAME") {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) > 0 && fields[0] == setupServerName {
			return setupPresence{registered: true}, nil
		}
	}
	return setupPresence{}, nil
}

// cleanChildEnv strips all WEBTILE_* variables (case-insensitively) so child harness CLIs
// never inherit webtile-search tokens or credentials.
func cleanChildEnv(environ []string) []string {
	prefix := brand.ScrubEnvPrefix()
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		key, _, hasEq := strings.Cut(kv, "=")
		if hasEq && len(key) >= len(prefix) && strings.EqualFold(key[:len(prefix)], prefix) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func defaultRunCommand(ctx context.Context, dir, bin string, args []string) (CommandResult, error) {
	if dir == "" {
		return CommandResult{}, errors.New("no folder to run " + bin + " in")
	}
	runCtx, cancel := context.WithTimeout(ctx, setupToolTimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, bin, args...) //nolint:gosec // bin resolved via LookPath; args from fixed harness templates.
	cmd.Dir = dir
	cmd.Env = cleanChildEnv(os.Environ())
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

type jsonServer struct {
	name  string
	scope string
}

func jsonServers(data []byte) ([]jsonServer, error) {
	var doc any
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("output is not JSON: %w", err)
	}
	if obj, ok := doc.(map[string]any); ok {
		doc = obj["servers"]
	}
	switch servers := doc.(type) {
	case []any:
		entries := make([]jsonServer, 0, len(servers))
		for _, item := range servers {
			obj, ok := item.(map[string]any)
			if !ok {
				return nil, errors.New("a server entry is not a JSON object")
			}
			name, _ := obj["name"].(string)
			scope, _ := obj["scope"].(string)
			entries = append(entries, jsonServer{name: name, scope: scope})
		}
		return entries, nil
	case map[string]any:
		entries := make([]jsonServer, 0, len(servers))
		for name := range servers {
			entries = append(entries, jsonServer{name: name})
		}
		return entries, nil
	default:
		return nil, errors.New("no server list in the output")
	}
}

func jsonPresent(res CommandResult) (setupPresence, error) {
	servers, err := jsonServers([]byte(res.Stdout))
	if err != nil {
		return setupPresence{}, res.describe(err.Error())
	}
	return setupPresence{registered: slices.ContainsFunc(servers, func(s jsonServer) bool {
		return s.name == setupServerName
	})}, nil
}

const piGlobalScope = "global"

func piPresent(res CommandResult) (setupPresence, error) {
	servers, err := jsonServers([]byte(res.Stdout))
	if err != nil {
		return setupPresence{}, res.describe(err.Error())
	}
	var presence setupPresence
	for _, s := range servers {
		if s.name != setupServerName {
			continue
		}
		switch s.scope {
		case "":
			return setupPresence{}, fmt.Errorf("the %s entry has no scope", setupServerName)
		case piGlobalScope:
			presence.registered = true
		default:
			presence.otherScope = s.scope
		}
	}
	return presence, nil
}

var claudeScopeLine = regexp.MustCompile(`(?m)^\s*Scope:\s*(\S+) config\b`)

func claudePresent(res CommandResult) (setupPresence, error) {
	if res.ExitCode != 0 {
		if strings.Contains(res.Stdout+res.Stderr, "No MCP server named") {
			return setupPresence{}, nil
		}
		return setupPresence{}, res.describe("claude mcp get failed")
	}
	match := claudeScopeLine.FindStringSubmatch(res.Stdout)
	if match == nil {
		return setupPresence{}, res.describe("no scope in the output")
	}
	if match[1] == "User" {
		return setupPresence{registered: true}, nil
	}
	return setupPresence{otherScope: strings.ToLower(match[1])}, nil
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
	ver := strings.TrimSpace(res.Stdout)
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
		return fmt.Sprintf("opencode %s is older than %d.%d; upgrade it with opencode upgrade and run %s setup again", ver, opencodeMinMajor, opencodeMinMinor, brand.BinaryName), nil
	}
	return "", nil
}
