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
	"runtime"
	"strings"
	"time"

	"github.com/webtile-oss/search/internal/brand"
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

func (r CommandResult) describe(reason string) error {
	text := strings.TrimSpace(r.Stderr)
	if text == "" {
		text = strings.TrimSpace(r.Stdout)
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
	LookPath      func(string) (string, error)
	Executable    func() (string, error)
	Argv0         string
	Euid          int
	OpenTerminal  func() (io.ReadCloser, error)
	Now           func() time.Time
	RunCommand    func(ctx context.Context, dir, bin string, args []string) (CommandResult, error)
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
	if e.RunCommand == nil {
		return defaultRunCommand(ctx, dir, bin, args)
	}
	return e.RunCommand(ctx, dir, bin, args)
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
	// Broken reports a registration that the harness cannot load, such as an opencode config that another
	// installed copy of opencode rejects. doctor reports it as a failure.
	Broken bool  `json:"broken,omitempty"`
	Err    error `json:"-"`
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
}

type setupStep struct {
	show string
	run  func(ctx context.Context) error
}

type setupRun struct {
	env           Env
	command       string
	dry           bool
	undo          bool
	piExposure    string
	explicitTools map[string]bool
	isolated      string
}

func (r setupRun) toolAddArgs(tool setupTool) []string {
	if tool.name == "pi" {
		return piAddArgsWithExposure(r.command, r.piExposure)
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
	writeSetupPlan(w, p.Command, p.Plans)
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
func Plan(ctx context.Context, opts Options, env Env) (PlanResult, error) {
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

	command, err := setupCommand(env)
	if err != nil {
		return PlanResult{}, err
	}

	run := setupRun{
		env:           env,
		command:       command,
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
		plans = append(plans, run.planTool(ctx, tool))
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

// CheckHarnesses inspects all supported harnesses without modifying any files.
func CheckHarnesses(ctx context.Context, env Env) []HarnessStatus {
	isolated, mkErr := createSetupFolder(env)
	if mkErr == nil {
		defer func() { _ = os.Remove(isolated) }()
	}
	run := setupRun{env: env, isolated: isolated}

	statuses := make([]HarnessStatus, 0, len(setupTools))
	for _, tool := range setupTools {
		statuses = append(statuses, run.checkHarness(ctx, tool, mkErr))
	}
	return statuses
}

func (r setupRun) checkHarness(ctx context.Context, tool setupTool, isolatedErr error) HarnessStatus {
	st := HarnessStatus{
		Name:           tool.name,
		Label:          tool.label,
		SkillInstalled: r.userSkillInstalled(tool),
	}

	bin, err := r.env.lookPath(tool.bin)
	if err != nil {
		if tool.cursorFallback {
			return r.checkCursorHarness(st)
		}
		st.Detail = "not installed"
		return st
	}

	st.Installed = true
	st.Via = "cli"
	if isolatedErr != nil {
		st.Err = fmt.Errorf("create isolated folder: %w", isolatedErr)
		st.Detail = "could not inspect: " + st.Err.Error()
		return st
	}

	res, err := r.env.runCommand(ctx, r.isolated, bin, tool.checkArgs)
	if err != nil {
		st.Err = err
		st.Detail = "could not read state: " + err.Error()
		return st
	}
	found, err := tool.present(res)
	if err != nil {
		st.Err = err
		st.Detail = fmt.Sprintf("could not read %s's %s: %v", tool.bin, tool.listName, err)
		return st
	}
	st.Connected = found.registered
	if st.Connected && tool.verifiedAdd {
		if verr := verifyOpencodeReaders(ctx, r.env, r.isolated, opencodeBinaries(r.env, bin)); verr != nil {
			st.Err = verr
			st.Broken = true
			st.Detail = "registered, but " + verr.Error()
			return st
		}
	}
	st.OtherScope = r.callerFolderScope(ctx, tool, bin, found)
	switch {
	case st.Connected && st.OtherScope != "":
		st.Detail = fmt.Sprintf("connected (also in %s scope)", st.OtherScope)
	case st.Connected:
		st.Detail = "connected"
	case st.OtherScope != "":
		st.Detail = fmt.Sprintf("not connected in managed scope (found in %s scope)", st.OtherScope)
	default:
		st.Detail = "not connected"
	}
	return st
}

func (r setupRun) checkCursorHarness(st HarnessStatus) HarnessStatus {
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
	for _, p := range plans {
		if p.state != setupChange {
			continue
		}
		err := runSetupSteps(ctx, p.steps)
		switch {
		case errors.Is(err, errAlreadyAdded):
			_, _ = fmt.Fprintf(stdout, "%s: already added, not touched\n", p.label)
		case errors.Is(err, errNotAdded):
			_, _ = fmt.Fprintf(stdout, "%s: not added, nothing to remove\n", p.label)
		case err != nil:
			failures++
			_, _ = fmt.Fprintf(stdout, "%s: failed\n", p.label)
			_, _ = fmt.Fprintf(stderr, "%s: setup: %s: %v\n", brand.BinaryName, p.label, err)
		case undo:
			_, _ = fmt.Fprintf(stdout, "%s: removed\n", p.label)
		case p.verb == "update":
			_, _ = fmt.Fprintf(stdout, "%s: updated\n", p.label)
		default:
			_, _ = fmt.Fprintf(stdout, "%s: added\n", p.label)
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

func setupCommand(env Env) (string, error) {
	exe, err := env.executable()
	if err != nil {
		return "", fmt.Errorf("cannot locate this binary: %w", err)
	}
	if found, err := env.lookPath(setupBareCommand); err == nil && sameFile(found, exe) {
		return setupBareCommand, nil
	}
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

func (r setupRun) planTool(ctx context.Context, tool setupTool) setupPlan {
	bin, err := r.env.lookPath(tool.bin)
	if err != nil {
		if tool.cursorFallback {
			return r.planCursor(tool)
		}
		return setupPlan{label: tool.label, state: setupSkipped, detail: tool.bin + " is not on PATH"}
	}
	if r.dry {
		return r.planDry(tool, bin)
	}

	p := setupPlan{label: tool.label, next: tool.next}
	if tool.gate != nil && !r.undo {
		reason, err := tool.gate(ctx, r.env, r.isolated, bin)
		if err != nil {
			return failedPlan(p, "could not check the version: "+err.Error())
		}
		if reason != "" {
			p.state = setupSkipped
			p.detail = reason + ", or add it by hand with: " + quoteCommand(append([]string{tool.bin}, r.toolAddArgs(tool)...))
			return p
		}
	}

	res, err := r.env.runCommand(ctx, r.isolated, bin, tool.checkArgs)
	if err != nil {
		return failedPlan(p, "could not read the current state: "+err.Error())
	}
	found, err := tool.present(res)
	if err != nil {
		return failedPlan(p, fmt.Sprintf("could not read %s's %s: %v", tool.bin, tool.listName, err))
	}
	note := scopeNote(r.callerFolderScope(ctx, tool, bin, found))
	if r.undo {
		if !found.registered {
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
		p.steps = []setupStep{r.commandStep(tool, bin, "remove", tool.removeArgs)}
		return p
	}
	if found.registered {
		p.state = setupUnchanged
		p.detail = withNote("already added, not touched", note)
		return p
	}
	p.state, p.verb = setupChange, "add"
	p.detail = note
	p.steps = []setupStep{r.commandStep(tool, bin, "add", r.toolAddArgs(tool))}
	return p
}

func (r setupRun) callerFolderScope(ctx context.Context, tool setupTool, bin string, managed setupPresence) string {
	if r.env.Cwd == "" {
		return ""
	}
	res, err := r.env.runCommand(ctx, r.env.Cwd, bin, tool.checkArgs)
	if err != nil {
		return ""
	}
	here, err := tool.present(res)
	if err != nil {
		return ""
	}
	if here.otherScope != "" {
		return here.otherScope
	}
	if tool.folderScope != "" && here.registered && !managed.registered {
		return tool.folderScope
	}
	return ""
}

func withNote(detail, note string) string {
	if note == "" {
		return detail
	}
	return detail + "; " + note
}

func (r setupRun) planDry(tool setupTool, bin string) setupPlan {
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
	p.steps = []setupStep{r.commandStep(tool, bin, p.verb, args)}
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

func (r setupRun) commandStep(tool setupTool, bin, verb string, args []string) setupStep {
	if verb == "add" && tool.verifiedAdd {
		return r.verifiedAddStep(tool, bin, args)
	}
	return setupStep{
		show: quoteCommand(append([]string{tool.bin}, args...)),
		run: func(ctx context.Context) error {
			res, err := r.env.runCommand(ctx, r.isolated, bin, args)
			if err != nil {
				return err
			}
			output := res.Stdout + res.Stderr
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

// verifiedAddStep runs "add" for a tool whose config other installed copies also read (opencode). It snapshots the
// global config files, runs the add, checks the result with every copy of the tool on the machine, and restores the
// files when the add fails or a copy cannot read the result.
func (r setupRun) verifiedAddStep(tool setupTool, bin string, args []string) setupStep {
	plain := setupStep{show: quoteCommand(append([]string{tool.bin}, args...))}
	plain.run = func(ctx context.Context) error {
		files := opencodeConfigFiles(r.env)
		snaps, err := snapshotFiles(files)
		if err != nil {
			return fmt.Errorf("back up the %s config before adding: %w", tool.bin, err)
		}
		res, err := r.env.runCommand(ctx, r.isolated, bin, args)
		if err == nil && res.ExitCode != 0 {
			err = res.describe(fmt.Sprintf("%s exited with status %d", tool.bin, res.ExitCode))
		}
		if err == nil {
			err = verifyOpencodeReaders(ctx, r.env, r.isolated, opencodeBinaries(r.env, bin))
		}
		if err == nil {
			return nil
		}
		if rerr := restoreFiles(snaps); rerr != nil {
			return errors.Join(err, fmt.Errorf("restoring the %s config also failed: %w", tool.bin, rerr))
		}
		return fmt.Errorf("%w (setup restored the previous %s config)", err, tool.bin)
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

func runSetupSteps(ctx context.Context, steps []setupStep) error {
	for _, step := range steps {
		if err := step.run(ctx); err != nil {
			return err
		}
	}
	return nil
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

func writeSetupPlan(w io.Writer, command string, plans []setupPlan) {
	_, _ = fmt.Fprintf(w, "command: %s\n", describeSetupCommand(command))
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
	}
}

func describeSetupCommand(command string) string {
	if command == setupBareCommand {
		return brand.BinaryName + " (PATH resolves it to this binary, so the name survives updates)"
	}
	return command + " (this binary; " + brand.BinaryName + " is not on PATH as this binary)"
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
