// Package update checks GitHub Releases for webtile-search and replaces the running
// executable with a SHA-256-verified build via an injected engine.HTTPDoer.
package update

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/webtile-oss/search/internal/brand"
	"github.com/webtile-oss/search/internal/engine"
)

const (
	defaultAPIBaseURL      = "https://api.github.com"
	defaultAPITimeout      = 30 * time.Second
	defaultDownloadTimeout = 10 * time.Minute
	maxReleaseBytes        = 4 << 20
)

// apiAllowedHosts restricts release metadata requests to GitHub API/web hosts.
var apiAllowedHosts = []string{"github.com", "api.github.com"}

// assetAllowedHosts restricts release asset & checksum downloads to official GitHub release hosts.
var assetAllowedHosts = []string{"github.com", "objects.githubusercontent.com", "release-assets.githubusercontent.com"}

// Client checks GitHub Releases and applies atomic self-updates using an injected engine.HTTPDoer.
type Client struct {
	// HTTP executes outbound HTTP requests through the SSRF-pinned client. Required.
	HTTP engine.HTTPDoer
	// APIBaseURL overrides https://api.github.com (for tests).
	APIBaseURL string
	// Repo overrides brand.Repo ("webtile-oss/search").
	Repo string
	// GOOS overrides runtime.GOOS.
	GOOS string
	// GOARCH overrides runtime.GOARCH.
	GOARCH string
	// ExePath overrides os.Executable(). Symlinks and non-regular files are refused.
	ExePath string
	// Force allows replacing an executable in a package-manager path (never overrides symlink refusal).
	Force bool
	// AllowHTTP permits plain http:// URLs in unit tests.
	AllowHTTP bool

	apiTimeout      time.Duration
	downloadTimeout time.Duration
}

// Release describes a published release and its verified platform asset URLs.
type Release struct {
	Tag          string
	PageURL      string
	AssetName    string
	ArchiveURL   string
	ChecksumsURL string
}

type apiRelease struct {
	TagName    string     `json:"tag_name"`
	Draft      bool       `json:"draft"`
	Prerelease bool       `json:"prerelease"`
	Assets     []apiAsset `json:"assets"`
}

type apiAsset struct {
	Name string `json:"name"`
	URL  string `json:"browser_download_url"`
}

// CheckLatest fetches the latest stable published release for the configured platform.
func (c *Client) CheckLatest(ctx context.Context) (*Release, error) {
	if c.HTTP == nil {
		return nil, errors.New("update HTTP client is required")
	}
	ctx, cancel := context.WithTimeout(ctx, orDefault(c.apiTimeout, defaultAPITimeout))
	defer cancel()

	raw, err := c.fetchRelease(ctx, "/repos/"+c.repo()+"/releases/latest")
	if err != nil {
		return nil, err
	}
	if raw.Draft || raw.Prerelease {
		return nil, fmt.Errorf("latest release %s is a draft or prerelease", raw.TagName)
	}
	return c.release(raw)
}

// ByTag fetches a specific release by git tag for the configured platform.
func (c *Client) ByTag(ctx context.Context, tag string) (*Release, error) {
	if c.HTTP == nil {
		return nil, errors.New("update HTTP client is required")
	}
	ctx, cancel := context.WithTimeout(ctx, orDefault(c.apiTimeout, defaultAPITimeout))
	defer cancel()

	raw, err := c.fetchRelease(ctx, "/repos/"+c.repo()+"/releases/tags/"+url.PathEscape(tag))
	if err != nil {
		return nil, err
	}
	return c.release(raw)
}

// InstallOwner reports the package manager owning the target executable, if any.
func (c *Client) InstallOwner() (manager, hint string, err error) {
	exe, err := c.targetExePath()
	if err != nil {
		return "", "", err
	}
	manager, hint = Managed(exe, c.goos())
	return manager, hint, nil
}

func (c *Client) fetchRelease(ctx context.Context, path string) (apiRelease, error) {
	resp, err := c.doGet(ctx, c.apiBaseURL()+path, apiAllowedHosts, maxReleaseBytes)
	if err != nil {
		return apiRelease{}, err
	}
	var raw apiRelease
	dec := json.NewDecoder(io.LimitReader(bytes.NewReader(resp.Body), maxReleaseBytes))
	if err := dec.Decode(&raw); err != nil {
		return apiRelease{}, fmt.Errorf("decode release from %s: %w", path, err)
	}
	return raw, nil
}

func (c *Client) release(raw apiRelease) (*Release, error) {
	if raw.TagName == "" {
		return nil, errors.New("release has no tag_name")
	}
	archive, err := archiveName(raw.TagName, c.goos(), c.goarch())
	if err != nil {
		return nil, err
	}
	archiveURL, err := c.assetURL(raw, archive)
	if err != nil {
		return nil, err
	}
	checksumsURL, err := c.assetURL(raw, checksumsName)
	if err != nil {
		return nil, err
	}
	return &Release{
		Tag:          raw.TagName,
		PageURL:      c.releasePageURL(raw.TagName),
		AssetName:    archive,
		ArchiveURL:   archiveURL,
		ChecksumsURL: checksumsURL,
	}, nil
}

func (c *Client) releasePageURL(tag string) string {
	return "https://github.com/" + c.repo() + "/releases/tag/" + url.PathEscape(tag)
}

func (c *Client) assetURL(raw apiRelease, name string) (string, error) {
	for _, a := range raw.Assets {
		if a.Name != name {
			continue
		}
		if err := c.validateDownloadURL(a.URL); err != nil {
			return "", fmt.Errorf("release %s asset %s: %w", raw.TagName, name, err)
		}
		return a.URL, nil
	}
	return "", fmt.Errorf("release %s has no asset %s", raw.TagName, name)
}

func (c *Client) validateDownloadURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return fmt.Errorf("invalid URL %q", rawURL)
	}
	if u.Scheme != "https" && (!c.AllowHTTP || u.Scheme != "http") {
		return fmt.Errorf("URL %q is not https", rawURL)
	}
	return nil
}

func (c *Client) doGet(ctx context.Context, rawURL string, allowedHosts []string, maxBytes int64) (engine.HTTPResponse, error) {
	hdr := make(http.Header)
	hdr.Set("User-Agent", brand.BinaryName+"-update")
	hdr.Set("Accept", "application/vnd.github+json")
	resp, err := c.HTTP.Do(ctx, engine.HTTPRequest{
		Method:       http.MethodGet,
		URL:          rawURL,
		Headers:      hdr,
		AllowedHosts: append([]string(nil), allowedHosts...),
		Tier:         engine.TierA,
		MaxBodyBytes: maxBytes,
	})
	if err != nil {
		return engine.HTTPResponse{}, fmt.Errorf("GET %s: %w", rawURL, err)
	}
	if resp.StatusCode != http.StatusOK {
		return engine.HTTPResponse{}, fmt.Errorf("GET %s: HTTP %d", rawURL, resp.StatusCode)
	}
	if int64(len(resp.Body)) > maxBytes {
		return engine.HTTPResponse{}, fmt.Errorf("GET %s: response exceeds %d bytes", rawURL, maxBytes)
	}
	return resp, nil
}

func (c *Client) apiBaseURL() string {
	if c.APIBaseURL == "" {
		return defaultAPIBaseURL
	}
	return strings.TrimSuffix(c.APIBaseURL, "/")
}

func (c *Client) repo() string {
	if c.Repo == "" {
		return brand.Repo
	}
	return c.Repo
}

func (c *Client) goos() string {
	if c.GOOS == "" {
		return runtime.GOOS
	}
	return c.GOOS
}

func (c *Client) goarch() string {
	if c.GOARCH == "" {
		return runtime.GOARCH
	}
	return c.GOARCH
}

// targetExePath returns the executable path to replace and validates that it exists as a regular
// non-symlink file.
func (c *Client) targetExePath() (string, error) {
	exe := c.ExePath
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return "", fmt.Errorf("locate running executable: %w", err)
		}
	}
	info, err := os.Lstat(exe)
	if err != nil {
		return "", fmt.Errorf("stat target executable %s: %w", exe, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("refusing to replace symlink executable %s", exe)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("refusing to replace non-regular executable %s", exe)
	}
	return exe, nil
}

func orDefault(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

func archiveName(tag, goos, goarch string) (string, error) {
	ver := strings.TrimPrefix(tag, "v")
	if ver == "" {
		return "", fmt.Errorf("release tag %q has no version", tag)
	}
	ext := ".tar.gz"
	if goos == "windows" {
		ext = ".zip"
	}
	return fmt.Sprintf("%s_%s_%s_%s%s", brand.BinaryName, ver, goos, goarch, ext), nil
}

func binaryName(goos string) string {
	if goos == "windows" {
		return brand.BinaryName + ".exe"
	}
	return brand.BinaryName
}
