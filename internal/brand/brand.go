// Package brand defines the Webtile brand identity, standalone Webtile Search product metadata,
// and the unified Webtile product catalog shared with installers and agent setup.
package brand

import (
	"path/filepath"
	"strings"
)

const (
	// BrandName is the human-readable brand display name shown in MCP metadata and CLI headers.
	BrandName = "Webtile" //nolint:revive // Public brand contract matching sibling Webtile repos.
	// BrandSlug is the canonical lowercase brand directory/namespace slug ("webtile").
	BrandSlug = "webtile" //nolint:revive // Public brand contract matching sibling Webtile repos.
	// BrandSiteURL is the canonical brand website URL.
	BrandSiteURL = "https://webtile.sh" //nolint:revive // Public brand contract matching sibling Webtile repos.
	// BrandEmail is the stable studio contact address used in polite API User-Agent headers.
	BrandEmail = "hello@webtile.sh" //nolint:revive // Public brand contract.
	// SiteURL is the canonical Webtile Search product URL advertised in MCP server metadata.
	SiteURL = "https://webtile.sh/search/"
	// Tagline is the short description advertised in MCP server metadata and CLI help.
	Tagline = "Single-binary web and vertical search engine and native MCP server."
	// BinaryName is the standalone CLI executable name, used on PATH, in installers, and as the MCP server key.
	BinaryName = "webtile-search"
	// Repo is the GitHub owner/name repository that publishes releases of the binary.
	Repo = "webtile-oss/search"
	// DefaultPort is the default loopback HTTP port for Webtile Search (Scrape=4242, Focus=4243, Search=4244, Track=4245).
	DefaultPort = 4244
	// DefaultListenAddr is the default loopback HTTP listen address for explicit `serve`.
	DefaultListenAddr = "127.0.0.1:4244"
	// HomebrewTap is the shared Homebrew tap repository under the Webtile organization.
	HomebrewTap = "webtile-oss/tap"
	// ScoopBucketName is the shared Windows Scoop bucket name.
	ScoopBucketName = "webtile-oss"
	// ScoopBucketURL is the shared Windows Scoop bucket repository URL.
	ScoopBucketURL = "https://github.com/webtile-oss/scoop-bucket"
	// UnifiedInstallShURL is the canonical single-command POSIX installer URL for Webtile products.
	UnifiedInstallShURL = "https://webtile.sh/install"
	// UnifiedInstallPs1URL is the canonical single-command PowerShell installer URL for Webtile products.
	UnifiedInstallPs1URL = "https://webtile.sh/install.ps1"
	// ProductsCatalogURL is the opt-in daily discovery endpoint for newly released Webtile tools (D8).
	ProductsCatalogURL = "https://webtile.sh/products.json"
)

// Product describes one shipping or installable tool under the Webtile brand.
type Product struct {
	// ID is the stable lowercase identifier of the product (for example "search", "scrape", "focus", "track").
	ID string `json:"id"`
	// Name is the short product name (for example "Search").
	Name string `json:"name"`
	// Title is the branded display title (for example "Webtile Search").
	Title string `json:"title"`
	// Binary is the standalone CLI executable name (for example "webtile-search").
	Binary string `json:"binary"`
	// Repo is the GitHub owner/name repository for the product.
	Repo string `json:"repo"`
	// SiteURL is the product documentation URL.
	SiteURL string `json:"site_url"`
	// DefaultPort is the product's default loopback HTTP port.
	DefaultPort int `json:"default_port"`
	// Summary is a concise one-line description of the product.
	Summary string `json:"summary"`
}

// ProductScrape describes the sibling Webtile Scrape product in the unified catalog.
var ProductScrape = Product{
	ID:          "scrape",
	Name:        "Scrape",
	Title:       "Webtile Scrape",
	Binary:      "webtile-scrape",
	Repo:        "webtile-oss/scrape",
	SiteURL:     "https://webtile.sh/scrape/",
	DefaultPort: 4242,
	Summary:     "Single-binary web scraper and native MCP server.",
}

// ProductFocus describes the sibling Webtile Focus product in the unified catalog.
var ProductFocus = Product{
	ID:          "focus",
	Name:        "Focus",
	Title:       "Webtile Focus",
	Binary:      "webtile-focus",
	Repo:        "webtile-oss/focus",
	SiteURL:     "https://webtile.sh/focus/",
	DefaultPort: 4243,
	Summary:     "Single-binary LSP code intelligence and native MCP server.",
}

// ProductSearch is the standalone product implemented by this repository.
var ProductSearch = Product{
	ID:          "search",
	Name:        "Search",
	Title:       "Webtile Search",
	Binary:      BinaryName,
	Repo:        Repo,
	SiteURL:     SiteURL,
	DefaultPort: DefaultPort,
	Summary:     Tagline,
}

// ProductTrack describes the sibling Webtile Track product in the unified catalog.
var ProductTrack = Product{
	ID:          "track",
	Name:        "Track",
	Title:       "Webtile Track",
	Binary:      "webtile-track",
	Repo:        "webtile-oss/track",
	SiteURL:     "https://webtile.sh/track/",
	DefaultPort: 4245,
	Summary:     "Single-binary codebase bug-pattern memory and native MCP server.",
}

// Products returns a fresh copy of the shipping product implemented in this binary.
func Products() []Product {
	return []Product{ProductSearch}
}

// Catalog returns a fresh copy of the known Webtile product catalog matching catalog.json.
func Catalog() []Product {
	return []Product{ProductScrape, ProductFocus, ProductSearch, ProductTrack}
}

// MCPServerName returns the canonical MCP server implementation name and harness registration key ("webtile-search").
func MCPServerName() string {
	return BinaryName
}

// MCPServerTitle returns the human-readable MCP server title for harness UIs ("Webtile Search").
func MCPServerTitle() string {
	return ProductSearch.Title
}

// ToolTitle returns the branded display title for an MCP tool action (for example "Webtile Search Batch").
func ToolTitle(action string) string {
	action = strings.TrimSpace(action)
	if action == "" {
		return ProductSearch.Title
	}
	return ProductSearch.Title + " " + action
}

// EnvPrefix returns the environment variable prefix derived from BinaryName ("WEBTILE_SEARCH_").
func EnvPrefix() string {
	return strings.ReplaceAll(strings.ToUpper(BinaryName), "-", "_") + "_"
}

// ScrubEnvPrefix returns the brand-wide environment variable prefix ("WEBTILE_") scrubbed from child processes.
func ScrubEnvPrefix() string {
	return strings.ToUpper(BrandSlug) + "_"
}

// EnvVar returns the full environment variable name for suffix under EnvPrefix.
func EnvVar(suffix string) string {
	return EnvPrefix() + suffix
}

// DirPath returns filepath.Join(base, "webtile", "search", elem...), isolating this tool's runtime, config, and cache
// directories cleanly under the Webtile namespace.
func DirPath(base string, elem ...string) string {
	parts := make([]string, 0, 3+len(elem))
	parts = append(parts, base, BrandSlug, ProductSearch.ID)
	parts = append(parts, elem...)
	return filepath.Join(parts...)
}

// ReleaseTagPathPrefix returns the GitHub path prefix of a release page for Repo ("/webtile-oss/search/releases/tag/").
func ReleaseTagPathPrefix() string {
	return "/" + Repo + "/releases/tag/"
}

// GoInstallTarget returns the canonical `go install` package target for BinaryName.
func GoInstallTarget() string {
	return "github.com/" + Repo + "/cmd/" + BinaryName + "@latest"
}

// PoliteUserAgent returns the honest contact User-Agent used for Tier A official public APIs.
func PoliteUserAgent(ver, contactEmail string) string {
	if strings.TrimSpace(ver) == "" {
		ver = "dev"
	}
	contact := strings.TrimSpace(contactEmail)
	if contact == "" {
		contact = BrandEmail
	}
	return BinaryName + "/" + ver + " (+mailto:" + contact + "; " + SiteURL + ")"
}
