package setup

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"github.com/webtile-oss/search/internal/brand"
	"github.com/webtile-oss/search/internal/updatecheck"
)

const setupUpdateCheckQuestion = "Check GitHub once a day for new " + brand.BinaryName + " releases and sibling Webtile tools?"

const updateCheckNoTerminalLine = "update check: off (no terminal to ask; enable with: " + brand.BinaryName + " setup --update-check=on)"

type updateCheckRequest struct {
	value string
	yes   bool
	undo  bool
	dry   bool
}

type updateCheckAction int

const (
	updateCheckUnknown updateCheckAction = iota
	updateCheckDone
	updateCheckWriteOn
	updateCheckWriteOff
	updateCheckAsk
	updateCheckRemove
)

type updateCheckPlan struct {
	action   updateCheckAction
	path     string
	envValue string
	status   string
	failed   bool
}

func planUpdateCheck(env Env, req updateCheckRequest) updateCheckPlan {
	configDir, err := env.userConfigDir()
	if err != nil {
		return updateCheckPlan{
			action: updateCheckDone,
			status: fmt.Sprintf("update check: not changed, the user config directory is unknown: %v", err),
			failed: true,
		}
	}
	path := updatecheck.SettingPathIn(configDir)
	envValue := env.getenv(updatecheck.EnvVar)

	if req.undo {
		if path == "" {
			return updateCheckPlan{action: updateCheckDone, status: "update check: not set, nothing to remove"}
		}
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return updateCheckPlan{action: updateCheckDone, status: "update check: not set, nothing to remove"}
		}
		if err != nil {
			return updateCheckPlan{
				action: updateCheckDone,
				status: fmt.Sprintf("update check: not changed, inspect %s: %v", path, err),
				failed: true,
			}
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return updateCheckPlan{
				action: updateCheckDone,
				status: fmt.Sprintf("update check: not changed, refusing symlink %s", path),
				failed: true,
			}
		}
		if req.dry {
			return updateCheckPlan{action: updateCheckDone, status: fmt.Sprintf("update check: would remove %s", path)}
		}
		return updateCheckPlan{
			action: updateCheckRemove,
			path:   path,
			status: fmt.Sprintf("update check: remove %s", path),
		}
	}

	if req.value == updatecheck.ModeOn {
		if req.dry {
			return updateCheckPlan{action: updateCheckDone, status: fmt.Sprintf("update check: would set mode=on in %s", path)}
		}
		return updateCheckPlan{
			action:   updateCheckWriteOn,
			path:     path,
			envValue: envValue,
			status:   fmt.Sprintf("update check: set mode=on in %s", path),
		}
	}
	if req.value == updatecheck.ModeOff {
		if req.dry {
			return updateCheckPlan{action: updateCheckDone, status: fmt.Sprintf("update check: would set mode=off in %s", path)}
		}
		return updateCheckPlan{
			action:   updateCheckWriteOff,
			path:     path,
			envValue: envValue,
			status:   fmt.Sprintf("update check: set mode=off in %s", path),
		}
	}

	mode, source, err := updatecheck.ResolveMode(envValue, path)
	if err != nil {
		return updateCheckPlan{
			action: updateCheckDone,
			status: fmt.Sprintf("update check: not changed, %v", err),
			failed: true,
		}
	}
	switch source {
	case updatecheck.EnvVar:
		return updateCheckPlan{
			action: updateCheckDone,
			status: fmt.Sprintf("update check: %s via %s (setting file not changed)", mode, updatecheck.EnvVar),
		}
	case updatecheck.SourceFile:
		return updateCheckPlan{
			action: updateCheckDone,
			status: fmt.Sprintf("update check: %s in %s (change with --update-check=on|off)", mode, path),
		}
	}

	// --yes answers the questions about the agent tools. It never answers this one: the daily release check contacts
	// GitHub, so it stays off until --update-check=on or a "y" on the terminal turns it on.
	if req.yes {
		return updateCheckPlan{
			action: updateCheckDone,
			status: "update check: off (not set); --yes never turns the daily release check on. Turn it on with: " + brand.BinaryName + " setup --update-check=on",
		}
	}
	if req.dry {
		return updateCheckPlan{
			action: updateCheckDone,
			status: "update check: off (a real interactive run asks [y/N], or pass --update-check=on)",
		}
	}
	return updateCheckPlan{
		action:   updateCheckAsk,
		path:     path,
		envValue: envValue,
		status:   "update check: off (will prompt interactively)",
	}
}

func askAndWriteUpdateCheck(p updateCheckPlan, r *bufio.Reader, stdout, stderr io.Writer) (failed bool) {
	// The default answer is no: only "y" or "yes" turns the update check on.
	mode := updatecheck.ModeOff
	if askYesNoDefaultNo(stderr, r, setupUpdateCheckQuestion) {
		mode = updatecheck.ModeOn
	}
	return writeUpdateCheckMode(p.path, mode, p.envValue, stdout)
}

func writeUpdateCheckMode(path, mode, envValue string, stdout io.Writer) (failed bool) {
	if path == "" {
		_, _ = fmt.Fprintln(stdout, "update check: not changed, update check path is empty")
		return true
	}
	if err := updatecheck.SetMode(path, mode); err != nil {
		_, _ = fmt.Fprintf(stdout, "update check: not changed, %v\n", err)
		return true
	}
	line := fmt.Sprintf("update check: %s, saved in %s", mode, path)
	if envValue != "" {
		line += fmt.Sprintf("; %s=%s still overrides at runtime", updatecheck.EnvVar, envValue)
	}
	_, _ = fmt.Fprintln(stdout, line)
	return false
}

func removeUpdateCheck(path string, stdout io.Writer) (failed bool) {
	removed, err := updatecheck.RemoveState(path)
	if err != nil {
		_, _ = fmt.Fprintf(stdout, "update check: not changed, %v\n", err)
		return true
	}
	if !removed {
		_, _ = fmt.Fprintln(stdout, "update check: not set, nothing to remove")
		return false
	}
	_, _ = fmt.Fprintf(stdout, "update check: removed %s\n", path)
	return false
}
