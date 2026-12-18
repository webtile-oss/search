package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/webtile-oss/search/internal/config"
)

var loadConfigFromEnv = config.LoadFromEnv

// csvStringList collects repeatable or comma-separated string flag values.
type csvStringList []string

func (l *csvStringList) String() string {
	if l == nil {
		return ""
	}
	return strings.Join(*l, ",")
}

func (l *csvStringList) Set(value string) error {
	for raw := range strings.SplitSeq(value, ",") {
		item := strings.TrimSpace(raw)
		if item != "" {
			*l = append(*l, item)
		}
	}
	return nil
}

// msTimeoutFlag accepts either integer milliseconds (e.g. "8000") or a Go duration (e.g. "8s").
type msTimeoutFlag int

func (m *msTimeoutFlag) String() string {
	if m == nil {
		return "0"
	}
	return strconv.Itoa(int(*m))
}

func (m *msTimeoutFlag) Set(value string) error {
	v := strings.TrimSpace(value)
	if n, err := strconv.Atoi(v); err == nil {
		*m = msTimeoutFlag(n)
		return nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return fmt.Errorf("invalid timeout %q (use milliseconds like 8000 or duration like 8s)", value)
	}
	*m = msTimeoutFlag(d.Milliseconds())
	return nil
}

type commonConfigFlags struct {
	tlsProfile        string
	egress            string
	wgConfig          string
	allowPrivate      bool
	githubTokenSource string
	contactEmail      string
	socket            string
}

func bindCommonConfigFlags(fs *flag.FlagSet, includeSearchOpts bool) *commonConfigFlags {
	def := config.Default()
	c := &commonConfigFlags{}
	fs.StringVar(&c.tlsProfile, "tls-profile", string(def.TLSProfile), "Tier B TLS profile: chrome, firefox, or std")
	fs.StringVar(&c.egress, "egress", string(def.Egress), "outbound egress mode: direct or wireguard")
	fs.StringVar(&c.wgConfig, "wg-config", def.WGConfigPath, "WireGuard configuration file path")
	fs.BoolVar(&c.allowPrivate, "allow-private", def.AllowPrivate, "allow private/loopback upstream targets")
	fs.StringVar(&c.socket, "socket", def.SocketPath, "daemon Unix socket path")
	if includeSearchOpts {
		fs.StringVar(&c.githubTokenSource, "github-token-source", string(def.GitHubTokenSrc), "GitHub token source: webtile or env")
		fs.StringVar(&c.contactEmail, "contact-email", def.ContactEmail, "opt-in polite pool contact email")
	}
	return c
}

func (c *commonConfigFlags) resolve(fs *flag.FlagSet, standalone bool) (config.Config, error) {
	cfg, err := loadConfigFromEnv()
	if err != nil {
		return config.Config{}, err
	}
	explicit := visitedFlags(fs)
	if explicit["tls-profile"] {
		cfg.TLSProfile = config.TLSProfile(strings.ToLower(strings.TrimSpace(c.tlsProfile)))
	}
	if explicit["egress"] {
		cfg.Egress = config.EgressMode(strings.ToLower(strings.TrimSpace(c.egress)))
	}
	if explicit["wg-config"] {
		cfg.WGConfigPath = strings.TrimSpace(c.wgConfig)
	}
	if explicit["allow-private"] {
		cfg.AllowPrivate = c.allowPrivate
	}
	if explicit["socket"] {
		cfg.SocketPath = strings.TrimSpace(c.socket)
	}
	if explicit["github-token-source"] {
		cfg.GitHubTokenSrc = config.GitHubTokenSource(strings.ToLower(strings.TrimSpace(c.githubTokenSource)))
		if cfg.GitHubTokenSrc == config.GitHubTokenSourceEnv && cfg.Credentials.GitHubToken == "" {
			// Apply ambient GITHUB_TOKEN if requested explicitly via flag.
			if tok := strings.TrimSpace(getenv("GITHUB_TOKEN")); tok != "" {
				cfg.Credentials.GitHubToken = tok
				if cfg.Credentials.Sources == nil {
					cfg.Credentials.Sources = make(map[string]string)
				}
				cfg.Credentials.Sources["github"] = "ambient_env"
			}
		}
	}
	if explicit["contact-email"] {
		cfg.ContactEmail = strings.TrimSpace(c.contactEmail)
	}
	if standalone || runtime.GOOS != "windows" {
		cfg.ListenAddr = "off"
	}
	if err := cfg.Validate(); err != nil {
		return config.Config{}, err
	}
	if !standalone {
		if err := cfg.ValidateSocket(); err != nil {
			return config.Config{}, err
		}
	}
	return cfg, nil
}

func visitedFlags(fs *flag.FlagSet) map[string]bool {
	explicit := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
	return explicit
}

// parseArgs parses flags interspersed with positional arguments and respects the "--" terminator.
func parseArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for i := 0; i < len(args); {
		arg := args[i]
		if arg == "--" {
			positional = append(positional, args[i+1:]...)
			return positional, nil
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positional = append(positional, arg)
			i++
			continue
		}
		name := strings.TrimLeft(arg, "-")
		if strings.ContainsRune(name, '=') {
			if err := fs.Parse(args[i : i+1]); err != nil {
				return nil, err
			}
			i++
			continue
		}
		f := fs.Lookup(name)
		if f == nil {
			if dashDigitArg(arg) {
				return nil, undefinedDashDigitFlag(fs, arg)
			}
			if err := fs.Parse(args[i : i+1]); err != nil {
				return nil, err
			}
			i++
			continue
		}
		if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
			if err := fs.Parse(args[i : i+1]); err != nil {
				return nil, err
			}
			i++
			continue
		}
		end := min(i+2, len(args))
		if err := fs.Parse(args[i:end]); err != nil {
			return nil, err
		}
		i = end
	}
	return positional, nil
}

// dashDigitArg reports whether arg is a single dash followed by a digit, such as -1 or -1.5. A command reads such an argument
// as a flag, so a negative target needs the -- separator.
func dashDigitArg(arg string) bool {
	return len(arg) >= 2 && arg[0] == '-' && arg[1] >= '0' && arg[1] <= '9'
}

// undefinedDashDigitFlag reports arg as an undefined flag, with the hint that a target starting with "-" needs "--" before
// it. It prints the message and the command's usage, as the flag package does for other undefined flags, and returns an
// error that the caller treats as a usage error.
func undefinedDashDigitFlag(fs *flag.FlagSet, arg string) error {
	err := fmt.Errorf("flag provided but not defined: %s; put -- before a target that starts with \"-\"", arg)
	_, _ = fmt.Fprintln(fs.Output(), err)
	if fs.Usage != nil {
		fs.Usage()
	}
	return err
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
