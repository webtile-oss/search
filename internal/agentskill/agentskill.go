// Package agentskill holds the embedded agent skill (SKILL.md) installed by "webtile-search setup"
// so coding agents know when to call search, search_batch, lookup, and engines.
package agentskill

import (
	"bytes"
	_ "embed"
	"strings"

	"github.com/webtile-oss/search/internal/brand"
)

// SkillName is the skill name and directory name in a harness skills folder.
const SkillName = "webtile-search"

// FileName is the exact skill filename agents discover.
const FileName = "SKILL.md"

// ManagedMarker is the HTML comment line identifying a setup-managed SKILL.md.
const ManagedMarker = "<!-- webtile-search:managed -->"

const (
	markerPrefix = "<!-- webtile-search:managed"
	markerWindow = 4096
	titleHeading = "# Webtile Search\n\n"
)

//go:embed webtile-search/SKILL.md
var source string

// Content returns a fresh copy of the embedded SKILL.md contents.
func Content() []byte {
	return []byte(source)
}

// Render returns the SKILL.md contents tailored for command. When command is empty or equals
// brand.BinaryName, it returns the unmodified embedded content.
func Render(command string) []byte {
	if command == "" || command == brand.BinaryName {
		return Content()
	}
	quoted := "`" + command + "`"
	if strings.Contains(command, "`") {
		quoted = `"` + command + `"`
	}
	note := "On this machine, run it as " + quoted + ": `" + brand.BinaryName + "` is not on PATH as this command. " +
		"Use that path wherever this file says `" + brand.BinaryName + "`.\n\n"
	i := strings.Index(source, titleHeading)
	if i < 0 {
		return Content()
	}
	cut := i + len(titleHeading)
	return []byte(source[:cut] + note + source[cut:])
}

// IsManaged reports whether data carries the setup-managed marker line near the top of the file.
func IsManaged(data []byte) bool {
	if len(data) > markerWindow {
		data = data[:markerWindow]
	}
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if bytes.Equal(trimmed, []byte(ManagedMarker)) || bytes.HasPrefix(trimmed, []byte(markerPrefix+" ")) {
			return true
		}
	}
	return false
}
