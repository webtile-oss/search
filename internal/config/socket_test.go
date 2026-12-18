package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// fakeSocketEnv builds a socketEnv for a host. vars are the environment variables, cache is the user cache directory
// ("" means it cannot be found), and private lists the directories that pass the private-directory check.
func fakeSocketEnv(goos string, vars map[string]string, cache string, private ...string) socketEnv {
	return socketEnv{
		goos:   goos,
		getenv: func(k string) string { return vars[k] },
		userCacheDir: func() (string, error) {
			if cache == "" {
				return "", errors.New("no cache dir")
			}
			return cache, nil
		},
		tempDir: func() string { return "/var/folders/ab/cdefgh1234/T" },
		uid:     501,
		privateDir: func(dir string) bool {
			for _, p := range private {
				if p == dir {
					return true
				}
			}
			return false
		},
	}
}

func TestMaxSocketPath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		goos string
		want int
	}{
		{"linux", 107},
		{"darwin", 103},
		{"ios", 103},
		{"freebsd", 103},
		{"windows", 0},
	}
	for _, tt := range tests {
		if got := MaxSocketPath(tt.goos); got != tt.want {
			t.Errorf("MaxSocketPath(%q) = %d, want %d", tt.goos, got, tt.want)
		}
	}
}

func TestCheckSocketPathNamesTheLimit(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		goos    string
		length  int
		wantErr string
	}{
		{name: "darwin 103 bytes fits", goos: "darwin", length: 103},
		{name: "darwin 104 bytes is refused", goos: "darwin", length: 104, wantErr: "104 bytes, longer than the 103 bytes"},
		{name: "linux 107 bytes fits", goos: "linux", length: 107},
		{name: "linux 108 bytes is refused", goos: "linux", length: 108, wantErr: "108 bytes, longer than the 107 bytes"},
		{name: "windows never refuses", goos: "windows", length: 400},
		{name: "empty path passes", goos: "darwin", length: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := ""
			if tt.length > 0 {
				path = "/" + strings.Repeat("s", tt.length-1)
			}
			err := checkSocketPathFor(path, tt.goos)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("checkSocketPathFor(%d bytes, %s) = %v, want nil", tt.length, tt.goos, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) || !strings.Contains(err.Error(), "--socket") || !strings.Contains(err.Error(), "WEBTILE_SEARCH_SOCKET") {
				t.Fatalf("checkSocketPathFor(%d bytes, %s) = %v, want an error with %q that names --socket and the environment variable", tt.length, tt.goos, err, tt.wantErr)
			}
		})
	}
}

func TestDefaultSocketPathStaysWithinTheSystemLimit(t *testing.T) {
	t.Parallel()
	shortRuntime := "/run/user/501"
	// 60 bytes of home plus the cache suffix overflow 103 bytes on Darwin: <cache>/webtile/search/run/daemon.sock.
	longCache := "/Users/" + strings.Repeat("h", 60) + "/Library/Caches"
	okCache := "/Users/me/Library/Caches"
	tests := []struct {
		name string
		env  socketEnv
		want string
	}{
		{
			name: "XDG_RUNTIME_DIR that fits is used on Linux",
			env:  fakeSocketEnv("linux", map[string]string{"XDG_RUNTIME_DIR": shortRuntime}, okCache),
			want: shortRuntime + "/webtile/search/daemon.sock",
		},
		{
			name: "XDG_RUNTIME_DIR that fits is used on Darwin",
			env:  fakeSocketEnv("darwin", map[string]string{"XDG_RUNTIME_DIR": "/tmp/rt"}, okCache),
			want: "/tmp/rt/webtile/search/daemon.sock",
		},
		{
			name: "Linux without XDG_RUNTIME_DIR probes a private /run/user/<uid> before the cache directory",
			env:  fakeSocketEnv("linux", nil, "/home/me/.cache", "/run/user/501"),
			want: "/run/user/501/webtile/search/daemon.sock",
		},
		{
			name: "Linux ignores /run/user/<uid> that is not private",
			env:  fakeSocketEnv("linux", nil, "/home/me/.cache"),
			want: "/home/me/.cache/webtile/search/run/daemon.sock",
		},
		{
			name: "Darwin never probes /run/user",
			env:  fakeSocketEnv("darwin", nil, okCache, "/run/user/501"),
			want: okCache + "/webtile/search/run/daemon.sock",
		},
		{
			name: "cache directory that fits is used",
			env:  fakeSocketEnv("darwin", nil, okCache),
			want: okCache + "/webtile/search/run/daemon.sock",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := defaultSocketPath(tt.env)
			if got != tt.want {
				t.Fatalf("defaultSocketPath() = %q, want %q", got, tt.want)
			}
			if limit := MaxSocketPath(tt.env.goos); len(got) > limit {
				t.Fatalf("defaultSocketPath() = %d bytes, over the %d-byte limit", len(got), limit)
			}
		})
	}

	t.Run("a too-long XDG_RUNTIME_DIR never falls back to /run/user or the cache directory", func(t *testing.T) {
		t.Parallel()
		longRuntime := "/" + strings.Repeat("x", 100)
		env := fakeSocketEnv("linux", map[string]string{"XDG_RUNTIME_DIR": longRuntime}, "/home/me/.cache", "/run/user/501")
		got := defaultSocketPath(env)
		wantPrefix := "/var/folders/ab/cdefgh1234/T/wts-"
		if !strings.HasPrefix(got, wantPrefix) || !strings.HasSuffix(got, "/daemon.sock") {
			t.Fatalf("defaultSocketPath() = %q, want a path under %s<hash>/daemon.sock", got, wantPrefix)
		}
		if len(got) > MaxSocketPath("linux") {
			t.Fatalf("defaultSocketPath() = %d bytes, over the Linux limit", len(got))
		}
	})

	t.Run("the hashed path of a too-long XDG_RUNTIME_DIR depends on its value", func(t *testing.T) {
		t.Parallel()
		first := fakeSocketEnv("linux", map[string]string{"XDG_RUNTIME_DIR": "/" + strings.Repeat("x", 100)}, "/home/me/.cache")
		second := fakeSocketEnv("linux", map[string]string{"XDG_RUNTIME_DIR": "/" + strings.Repeat("y", 100)}, "/home/me/.cache")
		if defaultSocketPath(first) == defaultSocketPath(second) {
			t.Fatal("two different too-long XDG_RUNTIME_DIR values share one socket path")
		}
		if again := defaultSocketPath(first); again != defaultSocketPath(first) {
			t.Fatalf("the fallback path is not stable: %q then %q", again, defaultSocketPath(first))
		}
	})

	t.Run("a too-long XDG_RUNTIME_DIR never shares the hashed path of a cache directory with the same path", func(t *testing.T) {
		t.Parallel()
		long := "/" + strings.Repeat("c", 100)
		withRuntime := fakeSocketEnv("linux", map[string]string{"XDG_RUNTIME_DIR": long}, "/home/me/.cache")
		withCache := fakeSocketEnv("linux", nil, long)
		if a, b := defaultSocketPath(withRuntime), defaultSocketPath(withCache); a == "" || a == b {
			t.Fatalf("runtime fallback %q and cache fallback %q must be two different non-empty paths", a, b)
		}
	})

	t.Run("a too-long XDG_RUNTIME_DIR with a too-long temporary directory gives no socket path", func(t *testing.T) {
		t.Parallel()
		env := fakeSocketEnv("linux", map[string]string{"XDG_RUNTIME_DIR": "/" + strings.Repeat("x", 100)}, "/home/me/.cache")
		env.tempDir = func() string { return "/" + strings.Repeat("t", 100) }
		if got := defaultSocketPath(env); got != "" {
			t.Fatalf("defaultSocketPath() = %q, want \"\" so that the daemon is reached over TCP", got)
		}
	})

	t.Run("a Darwin home of 60 bytes falls back to a short hashed directory", func(t *testing.T) {
		t.Parallel()
		env := fakeSocketEnv("darwin", nil, longCache)
		got := defaultSocketPath(env)
		wantPrefix := "/var/folders/ab/cdefgh1234/T/wts-"
		if !strings.HasPrefix(got, wantPrefix) || !strings.HasSuffix(got, "/daemon.sock") {
			t.Fatalf("defaultSocketPath() = %q, want a path under %s<hash>/daemon.sock", got, wantPrefix)
		}
		if len(got) > MaxSocketPath("darwin") {
			t.Fatalf("defaultSocketPath() = %d bytes, over the Darwin limit", len(got))
		}
		if again := defaultSocketPath(env); again != got {
			t.Fatalf("the fallback path is not stable: %q then %q", got, again)
		}
		other := fakeSocketEnv("darwin", nil, longCache+"2")
		if defaultSocketPath(other) == got {
			t.Fatal("two different cache directories share one fallback directory")
		}
	})

	t.Run("a long cache directory and a long temporary directory give no socket path", func(t *testing.T) {
		t.Parallel()
		env := fakeSocketEnv("darwin", nil, longCache)
		env.tempDir = func() string { return "/" + strings.Repeat("t", 100) }
		if got := defaultSocketPath(env); got != "" {
			t.Fatalf("defaultSocketPath() = %q, want \"\" so that the daemon is reached over TCP", got)
		}
	})

	t.Run("an unknown cache directory still gives a short path", func(t *testing.T) {
		t.Parallel()
		got := defaultSocketPath(fakeSocketEnv("darwin", nil, ""))
		if !strings.Contains(got, "/wts-") {
			t.Fatalf("defaultSocketPath() = %q, want the hashed temporary-directory path", got)
		}
	})

	t.Run("Windows serves TCP only", func(t *testing.T) {
		t.Parallel()
		if got := defaultSocketPath(fakeSocketEnv("windows", map[string]string{"XDG_RUNTIME_DIR": "/rt"}, okCache)); got != "" {
			t.Fatalf("defaultSocketPath() = %q, want \"\"", got)
		}
	})
}

// TestDefaultSocketPathOfTheRealHostFits checks the real host: whatever XDG_RUNTIME_DIR and the cache directory are, the
// default socket path is empty or within the limit.
func TestDefaultSocketPathOfTheRealHostFits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows serves TCP only")
	}
	t.Setenv("XDG_RUNTIME_DIR", "/"+strings.Repeat("r", 150))
	t.Setenv("XDG_CACHE_HOME", "/"+strings.Repeat("c", 150))
	t.Setenv("HOME", "/"+strings.Repeat("h", 150))
	got := DefaultSocketPath()
	if len(got) > MaxSocketPath(runtime.GOOS) {
		t.Fatalf("DefaultSocketPath() = %q (%d bytes), over the %d-byte limit", got, len(got), MaxSocketPath(runtime.GOOS))
	}
	if len(os.TempDir()) < 60 && got == "" {
		t.Fatal("DefaultSocketPath() is empty although the temporary directory has room")
	}
}

func TestIsPrivateDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("owner-only mode bits do not exist on Windows")
	}
	root := t.TempDir()
	private := filepath.Join(root, "private")
	shared := filepath.Join(root, "shared")
	for dir, mode := range map[string]os.FileMode{private: 0o700, shared: 0o755} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, mode); err != nil { //nolint:gosec // G302: the test needs a shared directory.
			t.Fatal(err)
		}
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(private, link); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]bool{private: true, shared: false, link: false, file: false, filepath.Join(root, "missing"): false} {
		if got := isPrivateDir(path); got != want {
			t.Errorf("isPrivateDir(%s) = %v, want %v", filepath.Base(path), got, want)
		}
	}
}

func TestValidateSocketRefusesAPathOverTheLimit(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows serves TCP only")
	}
	cfg := Default()
	cfg.SocketPath = "/" + strings.Repeat("s", MaxSocketPath(runtime.GOOS))
	err := cfg.ValidateSocket()
	if err == nil || !strings.Contains(err.Error(), "longer than the") {
		t.Fatalf("ValidateSocket() = %v, want an error that names the limit", err)
	}
	cfg.SocketPath = ""
	if err := cfg.ValidateSocket(); err != nil {
		t.Fatalf("ValidateSocket() with no socket path = %v, want nil", err)
	}
}

// TestCredentialEnvVarsAreTheOnesTheConfigurationReads sets each variable that CredentialEnvVars names and checks that
// loading the configuration picks it up, so the list that setup passes on to a harness cannot drift from the code that
// reads the variables.
func TestCredentialEnvVarsAreTheOnesTheConfigurationReads(t *testing.T) {
	names := CredentialEnvVars()
	if len(names) != 13 {
		t.Fatalf("CredentialEnvVars() lists %d names, want 13: %v", len(names), names)
	}
	t.Setenv("WEBTILE_SEARCH_CONFIG_FILE", filepath.Join(t.TempDir(), "none.toml"))
	t.Setenv("WEBTILE_SEARCH_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "none.toml"))
	for _, name := range names {
		t.Setenv(name, "sentinel-value")
	}
	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}
	// WEBTILE_SEARCH_SEARXNG_URL and WEBTILE_SEARCH_SEARXNG_URLS both record provenance under "searxng".
	if got := len(cfg.Credentials.Sources); got != len(names)-1 {
		t.Fatalf("%d credential sources came from the environment, want %d: %v", got, len(names)-1, cfg.Credentials.Sources)
	}
	if len(cfg.Credentials.SearXNGURLs) != 1 || cfg.Credentials.SearXNGURLs[0] != "sentinel-value" {
		t.Fatalf("expected WEBTILE_SEARCH_SEARXNG_URLS to populate SearXNGURLs, got %v", cfg.Credentials.SearXNGURLs)
	}
	for source, from := range cfg.Credentials.Sources {
		if from != "env" {
			t.Errorf("credential %q came from %q, want env", source, from)
		}
	}
	for _, name := range names {
		if !strings.HasPrefix(name, "WEBTILE_SEARCH_") {
			t.Errorf("%q does not carry the product prefix", name)
		}
	}
}
