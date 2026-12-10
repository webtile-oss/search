package update

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/webtile-oss/search/internal/brand"
)

const (
	checksumsName     = "checksums.txt"
	tempPattern       = "." + brand.BinaryName + "-update-*"
	maxChecksumsBytes = 1 << 20
	maxArchiveBytes   = 200 << 20
	maxBinaryBytes    = 200 << 20
	binaryMode        = 0o755
)

type sizeLimits struct {
	checksums int64
	archive   int64
	binary    int64
}

// Apply downloads the release archive and checksums.txt for rel via Client.HTTP, verifies the
// SHA-256 digest before extracting, refuses symlink or non-regular target executables, and
// atomically replaces the target executable.
func (c *Client) Apply(ctx context.Context, rel *Release) error {
	if c.HTTP == nil {
		return errors.New("update HTTP client is required")
	}
	if rel == nil {
		return errors.New("release is nil")
	}
	ctx, cancel := context.WithTimeout(ctx, orDefault(c.downloadTimeout, defaultDownloadTimeout))
	defer cancel()
	return c.apply(ctx, rel, sizeLimits{
		checksums: maxChecksumsBytes,
		archive:   maxArchiveBytes,
		binary:    maxBinaryBytes,
	})
}

func (c *Client) apply(ctx context.Context, rel *Release, limits sizeLimits) error {
	if err := c.validateDownloadURL(rel.ChecksumsURL); err != nil {
		return fmt.Errorf("checksums URL: %w", err)
	}
	if err := c.validateDownloadURL(rel.ArchiveURL); err != nil {
		return fmt.Errorf("archive URL: %w", err)
	}

	goos := c.goos()
	exe, err := c.targetExePath()
	if err != nil {
		return err
	}
	if !c.Force {
		if manager, hint := Managed(exe, goos); manager != "" {
			return fmt.Errorf("%s is managed by %s; %s (or pass --force)", exe, manager, hint)
		}
	}

	archiveNameVal := rel.AssetName
	if archiveNameVal == "" {
		var err error
		archiveNameVal, err = archiveName(rel.Tag, goos, c.goarch())
		if err != nil {
			return err
		}
	}

	sumsResp, err := c.doGet(ctx, rel.ChecksumsURL, assetAllowedHosts, limits.checksums)
	if err != nil {
		return err
	}
	wantSum, err := checksumFor(sumsResp.Body, archiveNameVal)
	if err != nil {
		return err
	}

	dir := filepath.Dir(exe)
	archivePath, err := c.downloadAndVerifyArchive(ctx, dir, rel.ArchiveURL, wantSum, limits.archive)
	if err != nil {
		return err
	}
	defer removeTemp(archivePath)

	binPath, err := stageBinary(dir, archivePath, goos, limits.binary)
	if err != nil {
		return err
	}

	// Re-verify target is still a regular non-symlink right before rename.
	if _, err := c.targetExePath(); err != nil {
		removeTemp(binPath)
		return err
	}

	if err := replaceExecutable(goos, binPath, exe); err != nil {
		removeTemp(binPath)
		return err
	}
	return nil
}

func (c *Client) downloadAndVerifyArchive(ctx context.Context, dir, rawURL string, want []byte, limit int64) (string, error) {
	resp, err := c.doGet(ctx, rawURL, assetAllowedHosts, limit)
	if err != nil {
		return "", err
	}
	got := sha256.Sum256(resp.Body)
	if !bytes.Equal(got[:], want) {
		return "", fmt.Errorf("checksum mismatch for %s: downloaded archive does not match checksums.txt", rawURL)
	}

	f, err := os.CreateTemp(dir, tempPattern)
	if err != nil {
		return "", fmt.Errorf("create archive temp file in %s: %w", dir, err)
	}
	tmpName := f.Name()
	_, writeErr := f.Write(resp.Body)
	closeErr := f.Close()
	if writeErr != nil {
		removeTemp(tmpName)
		return "", fmt.Errorf("write archive temp file: %w", writeErr)
	}
	if closeErr != nil {
		removeTemp(tmpName)
		return "", fmt.Errorf("close archive temp file: %w", closeErr)
	}
	return tmpName, nil
}

func stageBinary(dir, archivePath, goos string, limit int64) (path string, err error) {
	archive, err := os.Open(archivePath) //nolint:gosec // archivePath is a temp file created by downloadAndVerifyArchive.
	if err != nil {
		return "", fmt.Errorf("open archive: %w", err)
	}
	defer func() { _ = archive.Close() }()

	out, err := os.CreateTemp(dir, tempPattern)
	if err != nil {
		return "", fmt.Errorf("create binary temp file in %s: %w", dir, err)
	}
	defer func() {
		if err != nil {
			_ = out.Close()
			removeTemp(out.Name())
		}
	}()

	if err = extractBinary(archive, goos, limit, out); err != nil {
		return "", err
	}
	if err = out.Chmod(binaryMode); err != nil {
		return "", fmt.Errorf("chmod new executable: %w", err)
	}
	if err = out.Close(); err != nil {
		return "", fmt.Errorf("close new executable: %w", err)
	}
	return out.Name(), nil
}

func replaceExecutable(goos, newPath, exePath string) error {
	if goos != "windows" {
		if err := os.Rename(newPath, exePath); err != nil {
			return fmt.Errorf("replace executable %s: %w", exePath, err)
		}
		return nil
	}
	old := exePath + ".old"
	if err := os.Rename(exePath, old); err != nil {
		return fmt.Errorf("move running executable aside: %w", err)
	}
	if err := os.Rename(newPath, exePath); err != nil {
		if restoreErr := os.Rename(old, exePath); restoreErr != nil {
			return fmt.Errorf("replace executable %s: %w; restoring original also failed: %w", exePath, err, restoreErr)
		}
		return fmt.Errorf("replace executable %s: %w", exePath, err)
	}
	_ = os.Remove(old)
	return nil
}

func checksumFor(sums []byte, name string) ([]byte, error) {
	var digest []byte
	for _, line := range strings.Split(string(sums), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || strings.TrimPrefix(fields[1], "*") != name {
			continue
		}
		if digest != nil {
			return nil, fmt.Errorf("%s lists %s more than once", checksumsName, name)
		}
		decoded, err := hex.DecodeString(fields[0])
		if err != nil || len(decoded) != sha256.Size {
			return nil, fmt.Errorf("%s has an invalid SHA-256 for %s", checksumsName, name)
		}
		digest = decoded
	}
	if digest == nil {
		return nil, fmt.Errorf("%s has no line for %s", checksumsName, name)
	}
	return digest, nil
}

func removeTemp(path string) {
	_ = os.Remove(path)
}
