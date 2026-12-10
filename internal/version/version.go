// Package version holds build-time version metadata injected via -ldflags.
package version

import "runtime"

var (
	// Version is the semantic release tag or "dev".
	Version = "dev"
	// Commit is the short git commit SHA.
	Commit = "unknown"
	// Date is the UTC RFC3339 build timestamp.
	Date = "unknown"
)

// Info describes the compiled binary metadata.
type Info struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	Date      string `json:"date"`
	GoVersion string `json:"goVersion"`
	Platform  string `json:"platform"`
}

// Current returns the build metadata snapshot for this binary.
func Current() Info {
	return Info{
		Version:   Version,
		Commit:    Commit,
		Date:      Date,
		GoVersion: runtime.Version(),
		Platform:  runtime.GOOS + "/" + runtime.GOARCH,
	}
}
