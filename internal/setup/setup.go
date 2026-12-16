// Package setup connects the webtile-search MCP server, manages the embedded agent SKILL.md
// files, and configures the opt-in daily update check across supported coding agent harnesses.
package setup

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/webtile-oss/search/internal/brand"
	"github.com/webtile-oss/search/internal/harnesscan"
)

// Process exit codes returned by Run.
const (
	ExitOK      = 0
	ExitFailure = 1
	ExitUsage   = 2
)

var setupServerName = brand.MCPServerName()

const (
	setupMCPArg      = "mcp"
	setupBareCommand = brand.BinaryName
)

var setupToolTimeout = 60 * time.Second

const setupWaitDelay = time.Second

// Options controls one invocation of Plan, Apply, or Run.
type Options struct {
	Yes         bool
	DryRun      bool
	Undo        bool
	AllowRoot   bool
	Harness     string
	UpdateCheck string
	Skill       string
	PiExposure  string
}

// CommandResult holds the captured stdout, stderr, and exit code of one harness CLI invocation.
type CommandResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// ansiEscapePattern strips CSI, OSC, and G0 charset terminal escape sequences from relayed CLI output.
var ansiEscapePattern = regexp.MustCompile(`\x1b(?:\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|\([0-9A-Za-z])`)

func stripANSI(s string) string {
	if !strings.ContainsRune(s, '\x1b') {
		return s
	}
	return ansiEscapePattern.ReplaceAllString(s, "")
}

func (r CommandResult) describe(reason string) error {
	text := strings.TrimSpace(stripANSI(r.Stderr))
	if text == "" {
		text = strings.TrimSpace(stripANSI(r.Stdout))
	}
	if text == "" {
		return errors.New(reason)
	}
	return fmt.Errorf("%s: %s", reason, text)
}

// Env supplies host hooks read and called by Plan, Apply, Run, and CheckHarnesses.
type Env struct {
	Home          string
	UserConfigDir func() (string, error)
	UserCacheDir  func() (string, error)
	Cwd           string
	Getenv        func(string) string
	// Environ returns the whole environment as KEY=value entries, as os.Environ does. It is the base of the environment
	// of the tool commands. Nil means os.Environ.
	Environ func() []string
	// GOOS is the operating system, as runtime.GOOS reports it. Empty means the running one.
	GOOS string
	// LookPath resolves a command name on PATH. setup uses it to find out whether PATH resolves this binary; the agent
	// tools are found by the harness scan, which reads PATH through Getenv.
	LookPath     func(string) (string, error)
	Executable   func() (string, error)
	Argv0        string
	Euid         int
	OpenTerminal func() (io.ReadCloser, error)
	Now          func() time.Time
	// RunCommand runs bin with args in dir with the environment environ and returns what it printed. setup runs a tool only
	// to add or remove the server, to check a version before an add, and to check an opencode config after an add; it
	// never runs one to find out the current state.
	RunCommand func(ctx context.Context, dir, bin string, args, environ []string) (CommandResult, error)
}

// DefaultEnv returns an Env backed by the real host operating system.
func DefaultEnv() Env {
	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}
	argv0 := ""
	if len(os.Args) > 0 {
		argv0 = os.Args[0]
	}
	cwd, err := os.Getwd()
	if err != nil {
		cwd = ""
	}
	return Env{
		Home:          home,
		UserConfigDir: os.UserConfigDir,
		UserCacheDir:  os.UserCacheDir,
		Cwd:           cwd,
		Getenv:        os.Getenv,
		Environ:       os.Environ,
		GOOS:          runtime.GOOS,
		LookPath:      exec.LookPath,
		Executable:    os.Executable,
		Argv0:         argv0,
		Euid:          effectiveUID(),
		OpenTerminal:  openControllingTerminal,
		Now:           time.Now,
		RunCommand:    defaultRunCommand,
	}
}

func (e Env) getenv(key string) string {
	if e.Getenv == nil {
		return ""
	}
	return e.Getenv(key)
}

func (e Env) lookPath(file string) (string, error) {
	if e.LookPath == nil {
		return "", exec.ErrNotFound
	}
	return e.LookPath(file)
}

func (e Env) executable() (string, error) {
	if e.Executable == nil {
		return "", errors.New("executable path hook is not configured")
	}
	return e.Executable()
}

func (e Env) userConfigDir() (string, error) {
	if e.UserConfigDir == nil {
		return "", errors.New("user config directory hook is not configured")
	}
	return e.UserConfigDir()
}

func (e Env) userCacheDir() (string, error) {
	if e.UserCacheDir == nil {
		return "", errors.New("user cache directory hook is not configured")
	}
	return e.UserCacheDir()
}

func (e Env) openTerminal() (io.ReadCloser, error) {
	if e.OpenTerminal == nil {
		return nil, errors.New("no controlling terminal")
	}
	return e.OpenTerminal()
}

func (e Env) now() time.Time {
	if e.Now == nil {
		return time.Now()
	}
	return e.Now()
}

func (e Env) runCommand(ctx context.Context, dir, bin string, args []string) (CommandResult, error) {
	run := e.RunCommand
	if run == nil {
		run = defaultRunCommand
	}
	return run(ctx, dir, bin, args, e.childEnv())
}

// HarnessStatus reports whether webtile-search is connected to one agent harness.
type HarnessStatus struct {
	Name           string `json:"name"`
	Label          string `json:"label"`
	Installed      bool   `json:"installed"`
	Connected      bool   `json:"connected"`
	OtherScope     string `json:"otherScope,omitempty"`
	Via            string `json:"via,omitempty"`
	SkillInstalled bool   `json:"skillInstalled"`
	Detail         string `json:"detail"`
	// Broken reports a registration that the harness cannot start, such as an entry whose command does not exist.
	// doctor reports it as a failure.
	Broken bool `json:"broken,omitempty"`
	// Findings are the warnings and errors that the harness scan found about the tool.
	Findings []harnesscan.Finding `json:"findings,omitempty"`
	Err      error                `json:"-"`
}

// ValidHarnesses returns supported --harness values in canonical order, including compatibility
// aliases (such as "cursor" alongside "grok") so unified multi-product installs work with either name.
func ValidHarnesses() []string {
	names := make([]string, 0, len(setupTools)+1)
	for _, tool := range setupTools {
		names = append(names, tool.name)
		names = append(names, tool.aliases...)
	}
	return names
}

type setupState int

const (
	setupStateUnknown setupState = iota
	setupChange
	setupUnchanged
	setupSkipped
	setupManual
	setupFailed
)

type setupPlan struct {
	label  string
	state  setupState
	verb   string
	detail string
	steps  []setupStep
	next   string
	// notes are warnings from the harness scan that the user should read next to the plan.
	notes []string
}

type setupStep struct {
	show    string
	run     func(ctx context.Context) error
	runWarn func(ctx context.Context) ([]string, error)
}

type setupRun struct {
	env     Env
	command string
	// skillCommand is the command that the agent skill names. It is command, except that on macOS it stays the bare name
	// when PATH resolves it, because an agent runs shell commands with the user's PATH.
	skillCommand string
	// scan is what the read-only harness scan found. Every question about the state of a tool is answered from it, and no
	// tool command is run to ask.
	scan          harnesscan.Result
	dry           bool
	undo          bool
	piExposure    string
	explicitTools map[string]bool
	// isolated is the empty folder that every tool command runs in, so that the caller's folder cannot change what the
	// tools report. It is "" on a dry run, which runs no tool command.
	isolated string
}

// piAdapterDefaultExposure is the Pi MCP exposure mode Search defaults to when pi-mcp-adapter is
// detected in Pi's settings.json and --pi-exposure was not explicitly passed. Direct maps to
// directTools: true so webtile-search tools are immediately callable without editing mcp-adapter.json.
const piAdapterDefaultExposure = "direct"

// effectivePiExposure returns the Pi --exposure value to pass to `pi mcp add`: explicit
// --pi-exposure always wins; otherwise when pi-mcp-adapter is installed Search defaults to
// "direct"; otherwise empty (Pi built-in codemode default).
func (r setupRun) effectivePiExposure() string {
	if r.piExposure != "" {
		return r.piExposure
	}
	if h := r.scan.Harness("pi"); h != nil && h.PiMCPAdapterInstalled {
		return piAdapterDefaultExposure
	}
	return ""
}

func (r setupRun) toolAddArgs(tool setupTool) []string {
	if tool.name == "pi" {
		return piAddArgsWithExposure(r.command, r.effectivePiExposure())
	}
	return tool.addArgs(r.command)
}

// PlanResult captures a planned setup or undo pass before any side effects are applied.
type PlanResult struct {
	Command     string
	Plans       []setupPlan
	UpdateCheck updateCheckPlan
	SkillScope  string
	isolated    string
	goos        string
}

// HasChanges reports whether applying the plan will modify any harness, skill, or update-check state.
func (p PlanResult) HasChanges() bool {
	if countSetupState(p.Plans, setupChange) > 0 {
		return true
	}
	switch p.UpdateCheck.action {
	case updateCheckWriteOn, updateCheckWriteOff, updateCheckRemove:
		return true
	default:
		return false
	}
}

// Write renders the human-readable setup plan to w.
func (p PlanResult) Write(w io.Writer) {
	writeSetupPlan(w, p.Command, p.goos, p.Plans)
	if p.UpdateCheck.status != "" {
		_, _ = fmt.Fprintln(w, p.UpdateCheck.status)
	}
}

// Cleanup removes any temporary isolated folder created during planning.
func (p PlanResult) Cleanup(stderr io.Writer) {
	if p.isolated != "" {
		removeSetupFolder(stderr, p.isolated)
	}
}

type usageError struct{ err error }

func (e usageError) Error() string { return e.err.Error() }
func (e usageError) Unwrap() error { return e.err }

// Plan inspects the local machine and computes the setup plan without modifying user files or
// registering MCP servers. Callers that execute Apply or finish inspecting should call Cleanup.
func Plan(_ context.Context, opts Options, env Env) (PlanResult, error) {
	if opts.UpdateCheck != "" {
		if opts.UpdateCheck != "on" && opts.UpdateCheck != "off" {
			return PlanResult{}, usageError{fmt.Errorf("--update-check must be on or off, got %q", opts.UpdateCheck)}
		}
		if opts.Undo {
			return PlanResult{}, usageError{errors.New("--update-check cannot be used with --undo")}
		}
	}

	skillScope := opts.Skill
	if skillScope == "" {
		skillScope = SkillScopeUser
	}
	switch skillScope {
	case SkillScopeUser, SkillScopeProject, SkillScopeOff:
	default:
		return PlanResult{}, usageError{fmt.Errorf("--skill must be user, project or off, got %q", skillScope)}
	}

	piExposure := strings.ToLower(strings.TrimSpace(opts.PiExposure))
	switch piExposure {
	case "", "codemode", "deferred", "direct", "hidden":
	default:
		return PlanResult{}, usageError{fmt.Errorf("--pi-exposure must be codemode, deferred, direct, or hidden, got %q", opts.PiExposure)}
	}

	tools, explicitMap, err := selectSetupTools(opts.Harness)
	if err != nil {
		return PlanResult{}, usageError{err}
	}

	if env.Euid == 0 && !opts.AllowRoot {
		return PlanResult{}, usageError{errors.New("setup refuses to run as root because it would configure root's agents; run it as your user, or pass --allow-root")}
	}

	command, skillCommand, err := setupCommands(env)
	if err != nil {
		return PlanResult{}, err
	}

	run := setupRun{
		env:           env,
		command:       command,
		skillCommand:  skillCommand,
		scan:          Scan(env),
		dry:           opts.DryRun,
		undo:          opts.Undo,
		piExposure:    piExposure,
		explicitTools: explicitMap,
	}
	if !opts.DryRun {
		isolated, mkErr := createSetupFolder(env)
		if mkErr != nil {
			return PlanResult{}, fmt.Errorf("setup: cannot create an empty folder for tool commands: %w", mkErr)
		}
		run.isolated = isolated
	}

	plans := make([]setupPlan, 0, len(tools)+len(skillDirSpecs))
	for _, tool := range tools {
		plans = append(plans, run.planTool(tool))
	}
	plans = append(plans, run.planSkills(tools, skillScope)...)

	ucPlan := planUpdateCheck(env, updateCheckRequest{
		value: opts.UpdateCheck,
		yes:   opts.Yes,
		undo:  opts.Undo,
		dry:   opts.DryRun,
	})

	return PlanResult{
		Command:     command,
		Plans:       plans,
		UpdateCheck: ucPlan,
		SkillScope:  skillScope,
		isolated:    run.isolated,
		goos:        env.goos(),
	}, nil
}

// Apply executes a planned setup or undo operation, returning ExitOK or ExitFailure.
func Apply(ctx context.Context, p PlanResult, opts Options, env Env, stdout, stderr io.Writer) int {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}

	failures := countSetupState(p.Plans, setupFailed)
	if p.UpdateCheck.failed {
		failures++
	}

	if opts.DryRun {
		_, _ = fmt.Fprintln(stdout, "dry run: no tool command was run and no file was changed.")
		return setupExit(failures)
	}

	changes := countSetupState(p.Plans, setupChange)
	if opts.Undo {
		settingExists := p.UpdateCheck.action == updateCheckRemove
		if changes == 0 && !settingExists {
			_, _ = fmt.Fprintln(stdout, "nothing to change")
			return finishSetup(stdout, p.Plans, true, failures)
		}
		if !opts.Yes {
			tty, err := env.openTerminal()
			if err != nil {
				_, _ = fmt.Fprintf(stdout, "No terminal to answer on, so nothing was changed. %s\n", setupNoTerminalHint(p.Command, true, opts.Harness, p.SkillScope, runtime.GOOS))
				return setupExit(failures)
			}
			defer func() { _ = tty.Close() }()
			question := "Remove " + setupServerName + " from these tools?"
			if changes == 0 {
				question = "Remove the " + brand.BinaryName + " update-check setting?"
			}
			if !askSetupReader(stderr, bufio.NewReader(tty), question) {
				_, _ = fmt.Fprintln(stdout, "Nothing was changed.")
				return setupExit(failures)
			}
		}
		failures += applySetupPlans(ctx, p.Plans, true, stdout, stderr)
		if settingExists && removeUpdateCheck(p.UpdateCheck.path, stdout) {
			failures++
		}
		return finishSetup(stdout, p.Plans, true, failures)
	}

	if changes == 0 {
		switch p.UpdateCheck.action {
		case updateCheckWriteOn:
			if writeUpdateCheckMode(p.UpdateCheck.path, "on", p.UpdateCheck.envValue, stdout) {
				failures++
			}
		case updateCheckWriteOff:
			if writeUpdateCheckMode(p.UpdateCheck.path, "off", p.UpdateCheck.envValue, stdout) {
				failures++
			}
		case updateCheckAsk:
			tty, err := env.openTerminal()
			if err != nil {
				_, _ = fmt.Fprintln(stdout, updateCheckNoTerminalLine)
				_, _ = fmt.Fprintln(stdout, "nothing to change")
			} else {
				defer func() { _ = tty.Close() }()
				if askAndWriteUpdateCheck(p.UpdateCheck, bufio.NewReader(tty), stdout, stderr) {
					failures++
				}
			}
		default:
			_, _ = fmt.Fprintln(stdout, "nothing to change")
		}
		return finishSetup(stdout, p.Plans, false, failures)
	}

	var ttyReader *bufio.Reader
	if !opts.Yes {
		tty, err := env.openTerminal()
		if err != nil {
			if p.UpdateCheck.action == updateCheckAsk {
				_, _ = fmt.Fprintln(stdout, updateCheckNoTerminalLine)
			}
			_, _ = fmt.Fprintf(stdout, "No terminal to answer on, so nothing was changed. %s\n", setupNoTerminalHint(p.Command, false, opts.Harness, p.SkillScope, runtime.GOOS))
			return setupExit(failures)
		}
		defer func() { _ = tty.Close() }()
		ttyReader = bufio.NewReader(tty)
		if !askSetupReader(stderr, ttyReader, "Add "+setupServerName+" to these tools?") {
			_, _ = fmt.Fprintln(stdout, "Nothing was changed.")
			return setupExit(failures)
		}
	}

	failures += applySetupPlans(ctx, p.Plans, false, stdout, stderr)
	switch p.UpdateCheck.action {
	case updateCheckWriteOn:
		if writeUpdateCheckMode(p.UpdateCheck.path, "on", p.UpdateCheck.envValue, stdout) {
			failures++
		}
	case updateCheckWriteOff:
		if writeUpdateCheckMode(p.UpdateCheck.path, "off", p.UpdateCheck.envValue, stdout) {
			failures++
		}
	case updateCheckAsk:
		if askAndWriteUpdateCheck(p.UpdateCheck, ttyReader, stdout, stderr) {
			failures++
		}
	}
	return finishSetup(stdout, p.Plans, false, failures)
}

// Run executes `webtile-search setup` with opts against env.
func Run(ctx context.Context, opts Options, env Env, stdout, stderr io.Writer) int {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	plan, err := Plan(ctx, opts, env)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		if _, ok := errors.AsType[usageError](err); ok {
			return ExitUsage
		}
		return ExitFailure
	}
	defer plan.Cleanup(stderr)
	plan.Write(stdout)
	return Apply(ctx, plan, opts, env, stdout, stderr)
}

// CheckHarnesses inspects all supported harnesses without modifying any files or starting any program.
func CheckHarnesses(_ context.Context, env Env) []HarnessStatus {
	_, statuses := InspectHarnesses(env)
	return statuses
}

// InspectHarnesses reads the configuration of every supported harness, with no subprocess and no write, and returns the
// scan together with one status per harness. It starts no tool, no MCP server and no daemon.
func InspectHarnesses(env Env) (harnesscan.Result, []HarnessStatus) {
	run := setupRun{env: env, scan: Scan(env)}
	statuses := make([]HarnessStatus, 0, len(setupTools))
	for _, tool := range setupTools {
		statuses = append(statuses, run.checkHarness(tool))
	}
	return run.scan, statuses
}

func (r setupRun) checkHarness(tool setupTool) HarnessStatus {
	st := HarnessStatus{
		Name:           tool.name,
		Label:          tool.label,
		SkillInstalled: r.userSkillInstalled(tool),
	}
	h := r.scan.Harness(tool.name)
	if h == nil || !h.Installed {
		if tool.cursorFallback {
			return r.checkCursorHarness(st, r.scan.Harness("cursor"))
		}
		st.Detail = "not installed"
		return st
	}
	st.Installed = true
	st.Via = "cli"
	st.Findings = reportedFindings(h)
	st.Broken = h.Worst() == harnesscan.SeverityError
	if problem := h.UserFileProblem(); problem != nil {
		st.Err = errors.New(problem.Message)
		st.Detail = "could not read " + tool.bin + "'s configuration: " + problem.Message
		return st
	}
	user := h.User()
	if user != nil && !user.Disabled && brokenEntryReason(user, r.env.goos()) == "" {
		st.Connected = true
	}
	st.OtherScope = strings.Join(plannedScopes(h), " and ")
	switch {
	case user != nil && user.Disabled:
		st.Detail = "registered in " + user.Source + " but switched off"
	case user != nil && st.Broken:
		st.Detail = "registered in " + user.Source + ", but its command cannot start"
	case user != nil && st.OtherScope != "":
		st.Detail = fmt.Sprintf("connected (also in %s scope)", st.OtherScope)
	case user != nil:
		st.Detail = "connected"
	case st.OtherScope != "":
		st.Detail = fmt.Sprintf("not connected in managed scope (found in %s scope)", st.OtherScope)
	default:
		st.Detail = "not connected"
	}
	return st
}

// reportedFindings returns the findings of h that doctor reports: the warnings and the errors.
func reportedFindings(h *harnesscan.Harness) []harnesscan.Finding {
	var out []harnesscan.Finding
	for _, f := range h.Findings {
		if f.Severity != harnesscan.SeverityInfo {
			out = append(out, f)
		}
	}
	return out
}

func (r setupRun) checkCursorHarness(st HarnessStatus, h *harnesscan.Harness) HarnessStatus {
	if r.env.Home == "" {
		st.Detail = "not installed"
		return st
	}
	dir := filepath.Join(r.env.Home, ".cursor")
	info, err := os.Lstat(dir)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		st.Detail = "not installed"
		return st
	}
	st.Installed = true
	st.Via = "cursor-json"
	if h != nil {
		st.Findings = reportedFindings(h)
		st.Broken = h.Worst() == harnesscan.SeverityError
	}
	path := filepath.Join(dir, "mcp.json")
	file, err := loadCursorMCP(path)
	if err != nil {
		st.Err = err
		st.Detail = err.Error()
		return st
	}
	registered, err := file.registered()
	if err != nil {
		st.Err = err
		st.Detail = err.Error()
		return st
	}
	st.Connected = registered
	if registered {
		st.Detail = "connected via " + path
	} else {
		st.Detail = "not connected (" + path + ")"
	}
	return st
}

func applySetupPlans(ctx context.Context, plans []setupPlan, undo bool, stdout, stderr io.Writer) int {
	failures := 0
	for i := range plans {
		p := plans[i]
		if p.state != setupChange {
			continue
		}
		warnings, err := runSetupSteps(ctx, p.steps)
		skip, skipped := errors.AsType[*setupSkip](err)
		switch {
		case skipped:
			plans[i].state, plans[i].detail = setupSkipped, skip.reason
			_, _ = fmt.Fprintf(stdout, "%s: skipped, %s\n", p.label, skip.reason)
		case errors.Is(err, errAlreadyAdded):
			_, _ = fmt.Fprintf(stdout, "%s: already added, not touched\n", p.label)
		case errors.Is(err, errNotAdded):
			_, _ = fmt.Fprintf(stdout, "%s: not added, nothing to remove\n", p.label)
		case err != nil:
			failures++
			_, _ = fmt.Fprintf(stdout, "%s: failed\n", p.label)
			_, _ = fmt.Fprintf(stderr, "%s: setup: %s: %v\n", brand.BinaryName, p.label, err)
		case undo || p.verb == "remove":
			_, _ = fmt.Fprintf(stdout, "%s: removed\n", p.label)
		case p.verb == "update":
			_, _ = fmt.Fprintf(stdout, "%s: updated\n", p.label)
			for _, w := range warnings {
				_, _ = fmt.Fprintf(stdout, "    note: %s\n", w)
			}
		default:
			_, _ = fmt.Fprintf(stdout, "%s: added\n", p.label)
			for _, w := range warnings {
				_, _ = fmt.Fprintf(stdout, "    note: %s\n", w)
			}
		}
	}
	return failures
}

func finishSetup(stdout io.Writer, plans []setupPlan, undo bool, failures int) int {
	if undo {
		return setupExit(failures)
	}
	for _, p := range plans {
		connected := p.state == setupUnchanged || (p.state == setupChange && p.verb == "add")
		if connected && p.next != "" {
			_, _ = fmt.Fprintf(stdout, "Next: %s, then try searching docs, packages, or web results.\n", p.next)
		}
	}
	return setupExit(failures)
}

func setupExit(failures int) int {
	if failures > 0 {
		return ExitFailure
	}
	return ExitOK
}

func setupQuoteShellArg(value, goos string) (string, bool) {
	if goos == "windows" {
		if strings.Contains(value, `"`) {
			return "", false
		}
		return `"` + value + `"`, true
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'", true
}

func setupRerunArgs(undo bool, harness, skill, goos string) (string, bool) {
	parts := []string{"setup"}
	if undo {
		parts = append(parts, "--undo")
	}
	if harness != "" {
		quoted, ok := setupQuoteShellArg(harness, goos)
		if !ok {
			return "", false
		}
		parts = append(parts, "--harness", quoted)
	}
	if skill != "" && skill != SkillScopeUser {
		parts = append(parts, "--skill", skill)
	}
	parts = append(parts, "--yes")
	return strings.Join(parts, " "), true
}

func setupRerunHint(command string, undo bool, harness, skill, goos string) (hint string, ok bool) {
	args, ok := setupRerunArgs(undo, harness, skill, goos)
	if !ok {
		return "", false
	}
	if command == setupBareCommand {
		return setupBareCommand + " " + args, true
	}
	quoted, ok := setupQuoteShellArg(command, goos)
	if !ok {
		return "", false
	}
	if goos == "windows" {
		return "& " + quoted + " " + args, true
	}
	return quoted + " " + args, true
}

func setupNoTerminalHint(command string, undo bool, harness, skill, goos string) string {
	if hint, ok := setupRerunHint(command, undo, harness, skill, goos); ok {
		return "Run: " + hint
	}
	args, ok := setupRerunArgs(undo, harness, skill, goos)
	if !ok {
		return "This command has a double quote, which the hint cannot quote. Run setup again with --yes."
	}
	return "This binary's path has a double quote, which the hint cannot quote. Run setup from the folder " +
		filepath.Dir(command) + ` instead, with: .\` + filepath.Base(command) + " " + args
}

func selectSetupTools(list string) ([]setupTool, map[string]bool, error) {
	trimmed := strings.TrimSpace(list)
	if trimmed == "" || strings.EqualFold(trimmed, "all") {
		return setupTools, map[string]bool{}, nil
	}
	wanted := make(map[string]bool)
	for raw := range strings.SplitSeq(list, ",") {
		name := strings.ToLower(strings.TrimSpace(raw))
		if name == "all" {
			return setupTools, map[string]bool{}, nil
		}
		matched := ""
		for _, tool := range setupTools {
			if tool.matches(name) {
				matched = tool.name
				break
			}
		}
		if matched == "" {
			return nil, nil, fmt.Errorf("unknown harness %q (expected %s, or all)", name, strings.Join(ValidHarnesses(), ", "))
		}
		wanted[matched] = true
	}
	var selected []setupTool
	for _, tool := range setupTools {
		if wanted[tool.name] {
			selected = append(selected, tool)
		}
	}
	return selected, wanted, nil
}

// setupCommands returns the command that setup registers for the running binary, and the command that the agent skill
// names.
//
// Off macOS the command is the bare name when PATH resolves that name to this binary, so the registration survives
// updates. On macOS it is the stable absolute path instead: an app started from the desktop gets PATH=/usr/bin:/bin and
// cannot resolve a bare name (exit status 127). The path keeps symbolic links unresolved, so a Homebrew link such as
// /opt/homebrew/bin/webtile-search stays the link and never becomes a Cellar path that the next upgrade removes.
// Otherwise the command is the path that the binary was started from, or its executable path.
//
// The skill names the bare name whenever PATH resolves it, because an agent runs shell commands with the user's PATH.
func setupCommands(env Env) (registered, skill string, err error) {
	exe, err := env.executable()
	if err != nil {
		return "", "", fmt.Errorf("cannot locate this binary: %w", err)
	}
	bareOnPath := false
	if found, lerr := env.lookPath(setupBareCommand); lerr == nil && sameFile(found, exe) {
		bareOnPath = true
	}
	registered, err = absoluteSetupCommand(env, exe)
	if err != nil {
		return "", "", err
	}
	if bareOnPath {
		skill = setupBareCommand
		if env.goos() != "darwin" {
			registered = setupBareCommand
		}
	} else {
		skill = registered
	}
	return registered, skill, nil
}

// absoluteSetupCommand returns the absolute path to register for the binary at exe, with symbolic links left alone: the
// path that the binary was started from when it names the same file, else, on macOS, the Homebrew or per-user link that
// names it, else exe itself.
func absoluteSetupCommand(env Env, exe string) (string, error) {
	started := env.Argv0
	if started != "" && !strings.ContainsAny(started, `/\`) {
		resolved, err := env.lookPath(started)
		if err != nil {
			started = ""
		} else {
			started = resolved
		}
	}
	if started != "" {
		if abs, err := filepath.Abs(started); err == nil && sameFile(abs, exe) {
			return abs, nil
		}
	}
	if env.goos() == "darwin" {
		for _, dir := range darwinToolDirs(env.Home) {
			if link := filepath.Join(dir, setupBareCommand); sameFile(link, exe) {
				return link, nil
			}
		}
	}
	return filepath.Abs(exe)
}

func sameFile(a, b string) bool {
	infoA, err := os.Stat(a)
	if err != nil {
		return false
	}
	infoB, err := os.Stat(b)
	if err != nil {
		return false
	}
	return os.SameFile(infoA, infoB)
}

// planTool returns what setup does for tool. The state of the tool comes from the harness scan: no tool command runs to ask
// for it, so a plan, a dry run and an undo start no MCP server and leave no file behind. A dry run also runs nothing else;
// it shows the command that a real run runs.
func (r setupRun) planTool(tool setupTool) setupPlan {
	h := r.scan.Harness(tool.name)
	if h == nil || !h.Installed {
		if tool.cursorFallback {
			return r.planCursor(tool)
		}
		return setupPlan{label: tool.label, state: setupSkipped, detail: tool.bin + " is not on PATH"}
	}
	bin := toolBinary(h)
	if r.dry {
		return r.planDry(tool, h, bin)
	}

	p := setupPlan{label: tool.label, next: tool.next, notes: planNotes(h)}
	if problem := h.UserFileProblem(); problem != nil {
		return failedPlan(p, fmt.Sprintf("could not read %s's configuration: %s", tool.bin, problem.Message))
	}
	user := h.User()
	note := scopeNote(plannedScopes(h))
	if r.undo {
		if user == nil {
			p.state = setupUnchanged
			p.detail = withNote("not added, nothing to remove", note)
			return p
		}
		if tool.removeArgs == nil {
			p.state = setupManual
			p.detail = tool.manualRemove
			return p
		}
		p.state, p.verb = setupChange, "remove"
		p.detail = note
		p.steps = []setupStep{r.commandStep(tool, h, bin, "remove", tool.removeArgs)}
		return p
	}
	if user != nil {
		return r.planRegistered(tool, h, bin, user, p, note)
	}

	p.state, p.verb = setupChange, "add"
	p.detail = note
	p.steps = r.addSteps(tool, h, bin)
	if tool.gate != nil {
		p.steps = append([]setupStep{r.gateStep(tool, bin)}, p.steps...)
	}
	return p
}

// setupSkip is the result of a step that finds the tool unable to take the server yet. It is not a failure: setup prints
// the reason and the command to run by hand, and the exit status stays 0.
type setupSkip struct{ reason string }

func (e *setupSkip) Error() string { return e.reason }

// gateStep returns the step that checks, just before an add, that the tool can take the server (for opencode, its
// version). It runs only when the add runs, because reading a version starts the tool, and planning starts no tool.
func (r setupRun) gateStep(tool setupTool, bin string) setupStep {
	return setupStep{
		show: quoteCommand([]string{tool.bin, "--version"}) + " (checked before the add)",
		run: func(ctx context.Context) error {
			reason, err := tool.gate(ctx, r.env, r.isolated, bin)
			if err != nil {
				return fmt.Errorf("could not check the version: %w", err)
			}
			if reason != "" {
				return &setupSkip{reason: reason + ", or add it by hand with: " + quoteCommand(append([]string{tool.bin}, r.toolAddArgs(tool)...))}
			}
			return nil
		},
	}
}

// planRegistered plans a tool that already holds the server in the user scope. The entry is left alone, unless it cannot
// start the server (its command does not exist, or is a bare name that a desktop-launched tool cannot resolve) or, for
// Codex, it does not pass the runtime and data folder variables on. A tool that the user switched off stays off.
func (r setupRun) planRegistered(tool setupTool, h *harnesscan.Harness, bin string, user *harnesscan.Server, p setupPlan, note string) setupPlan {
	if reason := brokenEntryReason(user, r.env.goos()); reason != "" && tool.repair {
		p.state, p.verb = setupChange, "update"
		p.detail = withNote("the registered entry is replaced: "+reason, note)
		p.steps = r.repairSteps(tool, h, bin)
		return p
	}
	if tool.name == "pi" && !user.Disabled {
		targetExposure := r.piExposure
		if targetExposure == "" && h.PiMCPAdapterInstalled && user.Exposure == "" {
			targetExposure = piAdapterDefaultExposure
		}
		if targetExposure != "" && !strings.EqualFold(user.Exposure, targetExposure) {
			p.state, p.verb = setupChange, "update"
			detail := "setting Pi exposure to " + targetExposure
			if user.Exposure != "" {
				detail = fmt.Sprintf("changing Pi exposure from %s to %s", user.Exposure, targetExposure)
			} else if r.piExposure == "" && h.PiMCPAdapterInstalled {
				detail = "setting Pi exposure to " + targetExposure + " for pi-mcp-adapter"
			}
			p.detail = withNote(detail, note)
			p.steps = r.repairSteps(tool, h, bin)
			return p
		}
	}
	if missing := missingForwardedEnv(user); tool.forwardEnv && len(missing) > 0 && !user.Disabled {
		p.state, p.verb = setupChange, "update"
		p.detail = withNote("the entry does not pass "+strings.Join(missing, ", ")+" to the server, so the server and the command line can use different folders and credentials", note)
		p.steps = []setupStep{r.forwardEnvStep(h)}
		return p
	}
	p.state = setupUnchanged
	p.detail = withNote("already added, not touched", note)
	return p
}

// addSteps returns the steps that add the server with tool: its add command and, for a tool that needs it, the variables
// that the entry passes on to the server.
func (r setupRun) addSteps(tool setupTool, h *harnesscan.Harness, bin string) []setupStep {
	steps := []setupStep{r.commandStep(tool, h, bin, "add", r.toolAddArgs(tool))}
	if tool.forwardEnv {
		steps = append(steps, r.forwardEnvStep(h))
	}
	return steps
}

// repairSteps returns the steps that replace a registered entry. A tool whose add fails for an existing entry removes it
// first.
func (r setupRun) repairSteps(tool setupTool, h *harnesscan.Harness, bin string) []setupStep {
	steps := r.addSteps(tool, h, bin)
	if !tool.removeFirst || tool.removeArgs == nil {
		return steps
	}
	remove := r.commandStep(tool, h, bin, "remove", tool.removeArgs)
	return append([]setupStep{{
		show: remove.show,
		run: func(ctx context.Context) error {
			if err := remove.run(ctx); err != nil && !errors.Is(err, errNotAdded) {
				return err
			}
			return nil
		},
	}}, steps...)
}

// forwardEnvStep returns the step that makes the Codex entry pass the runtime, data and credential variables on to the
// server.
func (r setupRun) forwardEnvStep(h *harnesscan.Harness) setupStep {
	path := ""
	if len(h.UserFiles) > 0 {
		path = h.UserFiles[0]
	}
	names := codexForwardedEnv()
	return setupStep{
		show: fmt.Sprintf("set env_vars = [%s] on [mcp_servers.%s] in %s", strings.Join(names, ", "), setupServerName, path),
		run: func(context.Context) error {
			if path == "" {
				return errors.New("the Codex configuration file is unknown")
			}
			return editCodexEnvVars(path, names, r.env.scanEnv())
		},
	}
}

func withNote(detail, note string) string {
	if note == "" {
		return detail
	}
	return detail + "; " + note
}

// planDry returns the plan of a dry run for a tool that is installed: the command that a real run would run.
func (r setupRun) planDry(tool setupTool, h *harnesscan.Harness, bin string) setupPlan {
	p := setupPlan{label: tool.label, state: setupChange, next: tool.next}
	args := r.toolAddArgs(tool)
	p.verb = "add"
	if r.undo {
		if tool.removeArgs == nil {
			p.state = setupManual
			p.detail = tool.manualRemove
			return p
		}
		args = tool.removeArgs
		p.verb = "remove"
	}
	p.detail = "whether " + setupServerName + " is already registered is checked on a real run"
	p.steps = []setupStep{r.commandStep(tool, h, bin, p.verb, args)}
	if tool.forwardEnv && !r.undo {
		p.steps = append(p.steps, r.forwardEnvStep(h))
	}
	return p
}

func (r setupRun) planCursor(tool setupTool) setupPlan {
	p := setupPlan{label: tool.label, next: tool.next}
	if r.env.Home == "" {
		p.state = setupSkipped
		p.detail = "the home directory is unknown, so Cursor configuration cannot be found"
		return p
	}
	dir := filepath.Join(r.env.Home, ".cursor")
	if info, err := os.Lstat(dir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return failedPlan(p, fmt.Sprintf("refusing symlink directory %s", dir))
		}
		if !info.IsDir() {
			return failedPlan(p, fmt.Sprintf("%s is not a directory", dir))
		}
	} else if !r.explicitTools[tool.name] || r.undo {
		p.state = setupSkipped
		p.detail = dir + " does not exist"
		return p
	}

	path := filepath.Join(dir, "mcp.json")
	file, err := loadCursorMCP(path)
	if err != nil {
		return failedPlan(p, err.Error())
	}
	registered, err := file.registered()
	if err != nil {
		return failedPlan(p, err.Error())
	}
	p.detail = path
	if r.undo {
		if !registered {
			p.state = setupUnchanged
			p.detail = "not added, nothing to remove"
			return p
		}
		p.state, p.verb = setupChange, "remove"
		p.steps = []setupStep{r.cursorStep(file, nil)}
		return p
	}
	if registered {
		p.state = setupUnchanged
		p.detail = "already added to " + path + ", not touched"
		return p
	}
	p.state, p.verb = setupChange, "add"
	p.steps = []setupStep{r.cursorStep(file, cursorEntry(r.command))}
	return p
}

func failedPlan(p setupPlan, reason string) setupPlan {
	p.state = setupFailed
	p.detail = reason
	return p
}

var (
	errAlreadyAdded = errors.New("the server is already added")
	errNotAdded     = errors.New("the server is not added")
)

func createSetupFolder(env Env) (string, error) {
	cacheDir, err := env.userCacheDir()
	if err != nil {
		return "", err
	}
	if cacheDir == "" {
		return "", errors.New("user cache directory is empty")
	}
	parent := brand.DirPath(cacheDir)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", err
	}
	return os.MkdirTemp(parent, "setup-")
}

func removeSetupFolder(stderr io.Writer, dir string) {
	if err := os.Remove(dir); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: setup: could not remove the folder %s: %v\n", brand.BinaryName, dir, err)
	}
}

func (r setupRun) commandStep(tool setupTool, h *harnesscan.Harness, bin, verb string, args []string) setupStep {
	if verb == "add" && tool.verifiedAdd {
		return r.verifiedAddStep(tool, h, bin, args)
	}
	return setupStep{
		show: quoteCommand(append([]string{tool.bin}, args...)),
		run: func(ctx context.Context) error {
			res, err := r.env.runCommand(ctx, r.isolated, bin, args)
			if err != nil {
				return err
			}
			output := stripANSI(res.Stdout + res.Stderr)
			if verb == "add" && tool.addedText != "" && strings.Contains(output, tool.addedText) {
				return errAlreadyAdded
			}
			if verb == "remove" && tool.missingText != "" && strings.Contains(output, tool.missingText) {
				return errNotAdded
			}
			if res.ExitCode != 0 {
				return res.describe(fmt.Sprintf("%s exited with status %d", tool.bin, res.ExitCode))
			}
			return nil
		},
	}
}

// verifiedAddStep runs "add" for a tool whose global config is verified post-add (opencode). It snapshots the
// global config files, runs the add with the active binary, checks the result with the active binary as a hard
// gate (restoring the snapshotted files on failure), and reports incompatible or failing secondary installs as
// non-fatal warnings without rolling back the verified active install.
func (r setupRun) verifiedAddStep(tool setupTool, h *harnesscan.Harness, bin string, args []string) setupStep {
	plain := setupStep{show: quoteCommand(append([]string{tool.bin}, args...))}
	plain.runWarn = func(ctx context.Context) ([]string, error) {
		files := opencodeConfigFiles(r.env)
		snaps, err := snapshotFiles(files)
		if err != nil {
			return nil, fmt.Errorf("back up the %s config before adding: %w", tool.bin, err)
		}
		res, err := r.env.runCommand(ctx, r.isolated, bin, args)
		if err == nil && res.ExitCode != 0 {
			err = res.describe(fmt.Sprintf("%s exited with status %d", tool.bin, res.ExitCode))
		}
		var warnings []string
		if err == nil {
			var scanned []harnesscan.Binary
			if h != nil {
				scanned = h.Binaries
			}
			warnings, err = verifyOpencodeReaders(ctx, r.env, r.isolated, opencodeBinaries(r.env, bin, scanned))
		}
		if err == nil {
			return warnings, nil
		}
		if rerr := restoreFiles(snaps); rerr != nil {
			return nil, errors.Join(err, fmt.Errorf("restoring the %s config also failed: %w", tool.bin, rerr))
		}
		return nil, fmt.Errorf("%w (setup restored the previous %s config)", err, tool.bin)
	}
	return plain
}

func (r setupRun) cursorStep(file cursorMCPFile, entry map[string]any) setupStep {
	now := r.env.now()
	backup := cursorBackupPath(file.path, now)
	var show string
	switch {
	case entry == nil:
		show = fmt.Sprintf("back up %s to %s, then remove mcpServers.%s from %s", file.path, backup, setupServerName, file.path)
	case file.exists:
		show = fmt.Sprintf("back up %s to %s, then add mcpServers.%s to %s", file.path, backup, setupServerName, file.path)
	default:
		show = fmt.Sprintf("create %s with mcpServers.%s", file.path, setupServerName)
	}
	return setupStep{
		show: show,
		run: func(context.Context) error {
			current, err := loadCursorMCP(file.path)
			if err != nil {
				return err
			}
			updated, err := current.withServer(entry)
			if err != nil {
				return err
			}
			_, err = updated.save(now)
			return err
		},
	}
}

func runSetupSteps(ctx context.Context, steps []setupStep) ([]string, error) {
	var warnings []string
	for _, step := range steps {
		if step.runWarn != nil {
			ws, err := step.runWarn(ctx)
			warnings = append(warnings, ws...)
			if err != nil {
				return warnings, err
			}
			continue
		}
		if err := step.run(ctx); err != nil {
			return warnings, err
		}
	}
	return warnings, nil
}

func countSetupState(plans []setupPlan, state setupState) int {
	n := 0
	for _, p := range plans {
		if p.state == state {
			n++
		}
	}
	return n
}

func writeSetupPlan(w io.Writer, command, goos string, plans []setupPlan) {
	_, _ = fmt.Fprintf(w, "command: %s\n", describeSetupCommand(command, goos))
	for _, p := range plans {
		switch p.state {
		case setupChange:
			header := fmt.Sprintf("%s: %s", p.label, p.verb)
			if p.detail != "" {
				header += " (" + p.detail + ")"
			}
			_, _ = fmt.Fprintln(w, header)
			for _, step := range p.steps {
				_, _ = fmt.Fprintf(w, "    %s\n", step.show)
			}
		case setupUnchanged:
			_, _ = fmt.Fprintf(w, "%s: %s\n", p.label, p.detail)
		case setupSkipped:
			_, _ = fmt.Fprintf(w, "%s: skipped, %s\n", p.label, p.detail)
		case setupManual:
			_, _ = fmt.Fprintf(w, "%s: by hand, %s\n", p.label, p.detail)
		case setupFailed:
			_, _ = fmt.Fprintf(w, "%s: failed, %s\n", p.label, p.detail)
		default:
			_, _ = fmt.Fprintf(w, "%s: unexpected state %d\n", p.label, p.state)
		}
		for _, note := range p.notes {
			_, _ = fmt.Fprintf(w, "    note: %s\n", note)
		}
	}
}

// describeSetupCommand explains which command setup registers.
func describeSetupCommand(command, goos string) string {
	switch {
	case command == setupBareCommand:
		return brand.BinaryName + " (PATH resolves it to this binary, so the name survives updates)"
	case goos == "darwin":
		return command + " (absolute path: a tool started from the macOS desktop has no shell PATH, so a bare name would fail)"
	default:
		return command + " (this binary; " + brand.BinaryName + " is not on PATH as this binary)"
	}
}

func quoteCommand(argv []string) string {
	parts := make([]string, len(argv))
	for i, arg := range argv {
		if strings.ContainsAny(arg, " \t") {
			parts[i] = `"` + arg + `"`
		} else {
			parts[i] = arg
		}
	}
	return strings.Join(parts, " ")
}

func askSetupReader(stderr io.Writer, r *bufio.Reader, question string) bool {
	_, _ = fmt.Fprintf(stderr, "%s [Y/n] ", question)
	line, err := r.ReadString('\n')
	if err != nil && line == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "", "y", "yes":
		return true
	default:
		return false
	}
}

func askYesNoDefaultNo(stderr io.Writer, r *bufio.Reader, question string) bool {
	_, _ = fmt.Fprintf(stderr, "%s [y/N] ", question)
	line, err := r.ReadString('\n')
	if err != nil && line == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true
	default:
		return false
	}
}
