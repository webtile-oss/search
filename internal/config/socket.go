package config

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"

	"github.com/webtile-oss/search/internal/brand"
	"github.com/webtile-oss/search/internal/serr"
)

// Longest Unix socket paths, in bytes without the terminating NUL. sun_path holds 108 bytes on Linux and 104 bytes on
// Darwin and the BSDs.
const (
	maxSocketPathLinux = 107
	maxSocketPathBSD   = 103
	// socketFileName is the file name of the daemon socket in every runtime directory.
	socketFileName = "daemon.sock"
)

// MaxSocketPath returns the longest Unix socket path, in bytes, that the kernel of goos accepts: 107 on Linux and 103 on
// Darwin and the BSDs, which have a 104-byte sun_path. It returns 0 on Windows, which serves TCP only.
func MaxSocketPath(goos string) int {
	switch goos {
	case "windows", "plan9", "js", "wasip1":
		return 0
	case "darwin", "ios", "freebsd", "netbsd", "openbsd", "dragonfly":
		return maxSocketPathBSD
	default:
		return maxSocketPathLinux
	}
}

// ValidateSocket returns an invalid-request error that names the limit when SocketPath is longer than a Unix socket path
// on this system allows, so a command fails before it starts a daemon that could not bind. Commands that never use the
// daemon (standalone mode) do not call it.
func (c Config) ValidateSocket() error {
	if err := CheckSocketPath(c.SocketPath); err != nil {
		return serr.New(serr.CodeInvalidRequest, err.Error())
	}
	return nil
}

// CheckSocketPath returns an error that names the limit when path is longer than a Unix socket path on this system
// allows. An empty path and a system without Unix sockets pass: the daemon is then reached over TCP.
func CheckSocketPath(path string) error {
	return checkSocketPathFor(path, runtime.GOOS)
}

func checkSocketPathFor(path, goos string) error {
	limit := MaxSocketPath(goos)
	if limit == 0 || len(path) <= limit {
		return nil
	}
	return fmt.Errorf("socket path is %d bytes, longer than the %d bytes that %s allows for a Unix socket; use a shorter --socket path or %s (or leave both unset)", len(path), limit, goos, brand.EnvVar("SOCKET"))
}

// socketEnv supplies the host facts that the default socket path depends on. realSocketEnv returns the real host.
type socketEnv struct {
	goos string
	// getenv reads an environment variable.
	getenv func(string) string
	// userCacheDir returns the user's cache directory, as os.UserCacheDir does.
	userCacheDir func() (string, error)
	// tempDir returns the system temporary directory, as os.TempDir does.
	tempDir func() string
	// uid is the user ID that owns /run/user/<uid> and the fallback directory.
	uid int
	// privateDir reports whether dir is a directory that only the current user can enter: owned by uid, with no group or
	// other permission bits, and not a symbolic link.
	privateDir func(dir string) bool
}

func realSocketEnv() socketEnv {
	return socketEnv{
		goos:         runtime.GOOS,
		getenv:       os.Getenv,
		userCacheDir: os.UserCacheDir,
		tempDir:      os.TempDir,
		uid:          os.Getuid(),
		privateDir:   isPrivateDir,
	}
}

// DefaultSocketPath returns the Unix socket path that the daemon and its clients use when none is configured. It is the
// first of these that fits the longest socket path of the system (see MaxSocketPath):
//
//  1. $XDG_RUNTIME_DIR/webtile/search/daemon.sock;
//  2. on Linux, /run/user/<uid>/webtile/search/daemon.sock when that directory is private to the user, so a process that
//     lost XDG_RUNTIME_DIR (a harness that scrubs the environment of an MCP server) still reaches the same daemon;
//  3. <user cache dir>/webtile/search/run/daemon.sock;
//  4. <temporary dir>/wts-<hash>/daemon.sock, where hash identifies the user and the cache directory: a short directory
//     that the daemon creates with mode 0700 and refuses when someone else owns it.
//
// It returns "" on Windows, where only TCP is served, and when no path fits.
func DefaultSocketPath() string {
	return defaultSocketPath(realSocketEnv())
}

func defaultSocketPath(env socketEnv) string {
	limit := MaxSocketPath(env.goos)
	if limit == 0 {
		return ""
	}
	fits := func(path string) bool { return len(path) <= limit }
	if dir := env.getenv("XDG_RUNTIME_DIR"); dir != "" {
		if path := brand.DirPath(dir, socketFileName); fits(path) {
			return path
		}
	}
	if env.goos == "linux" {
		run := "/run/user/" + strconv.Itoa(env.uid)
		if path := brand.DirPath(run, socketFileName); fits(path) && env.privateDir(run) {
			return path
		}
	}
	cache, err := env.userCacheDir()
	if err == nil {
		if path := brand.DirPath(cache, "run", socketFileName); fits(path) {
			return path
		}
	}
	sum := sha256.Sum256([]byte(strconv.Itoa(env.uid) + "\x00" + cache))
	short := filepath.Join(env.tempDir(), "wts-"+hex.EncodeToString(sum[:4]), socketFileName)
	if fits(short) {
		return short
	}
	return ""
}
