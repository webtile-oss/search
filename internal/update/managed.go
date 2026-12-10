package update

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/webtile-oss/search/internal/brand"
)

// Managed reports the package manager that owns the executable at exePath and the command that
// upgrades it. It returns empty strings for a standalone install.
func Managed(exePath, _ string) (manager, hint string) {
	slashed := strings.ReplaceAll(filepath.ToSlash(exePath), `\`, "/")
	lower := strings.ToLower(slashed)
	bin := brand.BinaryName
	switch {
	case strings.Contains(slashed, "/Cellar/"), strings.Contains(slashed, "/Caskroom/"),
		strings.Contains(slashed, "/homebrew/"), strings.Contains(slashed, "/linuxbrew/"):
		return "homebrew", "brew upgrade " + bin
	case strings.Contains(lower, "/scoop/"):
		return "scoop", "scoop update " + bin
	case strings.HasPrefix(slashed, "/usr/bin/"), strings.HasPrefix(slashed, "/bin/"),
		strings.HasPrefix(slashed, "/usr/sbin/"), strings.HasPrefix(slashed, "/usr/lib/"):
		return "system package manager", fmt.Sprintf("update it with your system package manager (dnf upgrade %s / apt install --only-upgrade %s / apk upgrade %s)", bin, bin, bin)
	case strings.Contains(slashed, "/nix/store/"):
		return "nix", "update it through nix"
	case strings.Contains(slashed, "/snap/"):
		return "snap", "snap refresh " + bin
	case strings.Contains(lower, "/go/bin/"):
		return "go install", "go install " + brand.GoInstallTarget()
	}
	return "", ""
}
