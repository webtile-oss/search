package feeds

import (
	"bufio"
	"bytes"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/webtile-oss/search/internal/serr"
)

// LoadFeedsFile reads and validates a feeds.toml file (bounded regular file, refusing symlinks).
// It supports top-level `pack = "tech"` and repeated `[[feeds]]` (or `[[feed]]`) tables with
// name, url, tags, vertical, and license keys.
func LoadFeedsFile(path string) (FeedConfig, error) {
	data, err := readRegularFileBounded(path, MaxConfigFileBytes, "feeds file")
	if err != nil {
		return FeedConfig{}, err
	}
	return ParseFeedsTOML(data)
}

// FileExists reports whether path exists as a non-symlink regular file without reading its contents.
func FileExists(path string) bool {
	p := strings.TrimSpace(path)
	if p == "" {
		return false
	}
	info, err := os.Lstat(p) //nolint:gosec // Checking configured feeds.toml presence without following symlinks.
	return err == nil && info.Mode().IsRegular()
}

// ParseFeedsTOML parses a minimal TOML subset for feeds.toml without external dependencies.
func ParseFeedsTOML(data []byte) (FeedConfig, error) {
	var cfg FeedConfig
	var current *FeedSource

	flushCurrent := func(lineNo int) error {
		if current == nil {
			return nil
		}
		src := *current
		current = nil
		src.URL = strings.TrimSpace(src.URL)
		if src.URL == "" {
			return serr.New(serr.CodeInvalidRequest, fmt.Sprintf("feeds file before line %d: [[feeds]] entry missing url", lineNo))
		}
		if err := validateFeedURL(src.URL); err != nil {
			return serr.Wrap(serr.CodeInvalidRequest, fmt.Sprintf("feeds file before line %d: invalid feed url", lineNo), err)
		}
		if src.Name == "" {
			src.Name = defaultFeedNameFromURL(src.URL)
		}
		src.Vertical = normalizeFeedVertical(src.Vertical)
		cfg.Feeds = append(cfg.Feeds, src)
		if len(cfg.Feeds) > MaxConfiguredFeeds {
			return serr.New(serr.CodeInvalidRequest, fmt.Sprintf("feeds file exceeds maximum of %d feeds", MaxConfiguredFeeds))
		}
		return nil
	}

	sc := bufio.NewScanner(bytes.NewReader(data))
	lineNo := 0
	for sc.Scan() {
		lineNo++
		rawLine := sc.Text()
		if lineNo == 1 {
			rawLine = strings.TrimPrefix(rawLine, "\uFEFF")
		}
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[[") {
			header := stripInlineComment(line)
			if !strings.HasSuffix(header, "]]") {
				return FeedConfig{}, serr.New(serr.CodeInvalidRequest, fmt.Sprintf("feeds file line %d: malformed table header", lineNo))
			}
			secName := strings.ToLower(strings.TrimSpace(header[2 : len(header)-2]))
			if secName != "feeds" && secName != "feed" {
				return FeedConfig{}, serr.New(serr.CodeInvalidRequest, fmt.Sprintf("feeds file line %d: unknown section [[%s]]", lineNo, secName))
			}
			if err := flushCurrent(lineNo); err != nil {
				return FeedConfig{}, err
			}
			current = &FeedSource{}
			continue
		}
		if strings.HasPrefix(line, "[") {
			return FeedConfig{}, serr.New(serr.CodeInvalidRequest, fmt.Sprintf("feeds file line %d: use [[feeds]] array tables", lineNo))
		}

		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return FeedConfig{}, serr.New(serr.CodeInvalidRequest, fmt.Sprintf("feeds file line %d: expected key = value", lineNo))
		}
		key := strings.ToLower(strings.TrimSpace(k))

		if current == nil {
			switch key {
			case "pack", "feeds_pack":
				val, err := parseTOMLValue(v)
				if err != nil {
					return FeedConfig{}, serr.New(serr.CodeInvalidRequest, fmt.Sprintf("feeds file line %d: %v", lineNo, err))
				}
				cfg.Pack = strings.TrimSpace(val)
			default:
				return FeedConfig{}, serr.New(serr.CodeInvalidRequest, fmt.Sprintf("feeds file line %d: unknown top-level key %q", lineNo, key))
			}
			continue
		}

		switch key {
		case "name":
			val, err := parseTOMLValue(v)
			if err != nil {
				return FeedConfig{}, serr.New(serr.CodeInvalidRequest, fmt.Sprintf("feeds file line %d: %v", lineNo, err))
			}
			current.Name = strings.TrimSpace(val)
		case "url":
			val, err := parseTOMLValue(v)
			if err != nil {
				return FeedConfig{}, serr.New(serr.CodeInvalidRequest, fmt.Sprintf("feeds file line %d: %v", lineNo, err))
			}
			current.URL = strings.TrimSpace(val)
		case "vertical":
			val, err := parseTOMLValue(v)
			if err != nil {
				return FeedConfig{}, serr.New(serr.CodeInvalidRequest, fmt.Sprintf("feeds file line %d: %v", lineNo, err))
			}
			lv := strings.ToLower(strings.TrimSpace(val))
			if lv != "" && lv != "news" && lv != "web" {
				return FeedConfig{}, serr.New(serr.CodeInvalidRequest, fmt.Sprintf("feeds file line %d: vertical must be news or web", lineNo))
			}
			current.Vertical = lv
		case "license":
			val, err := parseTOMLValue(v)
			if err != nil {
				return FeedConfig{}, serr.New(serr.CodeInvalidRequest, fmt.Sprintf("feeds file line %d: %v", lineNo, err))
			}
			current.License = strings.TrimSpace(val)
		case "tags":
			tags, err := parseTOMLStringList(v)
			if err != nil {
				return FeedConfig{}, serr.New(serr.CodeInvalidRequest, fmt.Sprintf("feeds file line %d: %v", lineNo, err))
			}
			current.Tags = tags
		default:
			return FeedConfig{}, serr.New(serr.CodeInvalidRequest, fmt.Sprintf("feeds file line %d: unknown feed key %q", lineNo, key))
		}
	}
	if err := sc.Err(); err != nil {
		return FeedConfig{}, err
	}
	if err := flushCurrent(lineNo + 1); err != nil {
		return FeedConfig{}, err
	}
	cfg.Feeds = DedupeSources(cfg.Feeds)
	return cfg, nil
}

// DedupeSources returns a deduplicated slice of valid FeedSources preserving first-seen order
// and enforcing MaxConfiguredFeeds.
func DedupeSources(sources []FeedSource) []FeedSource {
	if len(sources) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(sources))
	out := make([]FeedSource, 0, min(len(sources), MaxConfiguredFeeds))
	for _, s := range sources {
		u := strings.TrimSpace(s.URL)
		if u == "" || validateFeedURL(u) != nil {
			continue
		}
		key := strings.ToLower(u)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		s.URL = u
		if strings.TrimSpace(s.Name) == "" {
			s.Name = defaultFeedNameFromURL(u)
		}
		s.Vertical = normalizeFeedVertical(s.Vertical)
		out = append(out, s)
		if len(out) >= MaxConfiguredFeeds {
			break
		}
	}
	return out
}

func validateFeedURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return err
	}
	if u.User != nil {
		return fmt.Errorf("userinfo not allowed in feed URL")
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return fmt.Errorf("feed URL scheme must be http or https")
	}
	if strings.TrimSpace(u.Hostname()) == "" {
		return fmt.Errorf("feed URL missing host")
	}
	return nil
}

func defaultFeedNameFromURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" {
		return "Feed"
	}
	return strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
}

func stripInlineComment(line string) string {
	inDouble := false
	inSingle := false
	escaped := false
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if inDouble {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if ch == '\'' {
				inSingle = false
			}
			continue
		}
		switch ch {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '#':
			return strings.TrimSpace(line[:i])
		}
	}
	return strings.TrimSpace(line)
}

func parseTOMLValue(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if s[0] == '"' {
		escaped := false
		for i := 1; i < len(s); i++ {
			if escaped {
				escaped = false
				continue
			}
			if s[i] == '\\' {
				escaped = true
				continue
			}
			if s[i] == '"' {
				rest := strings.TrimSpace(s[i+1:])
				if rest != "" && !strings.HasPrefix(rest, "#") {
					return "", fmt.Errorf("unexpected trailing characters after string")
				}
				val, err := strconv.Unquote(s[:i+1])
				if err != nil {
					return "", fmt.Errorf("invalid double-quoted string: %w", err)
				}
				return val, nil
			}
		}
		return "", fmt.Errorf("unterminated double-quoted string")
	}
	if s[0] == '\'' {
		end := strings.IndexByte(s[1:], '\'')
		if end < 0 {
			return "", fmt.Errorf("unterminated single-quoted string")
		}
		closeIdx := 1 + end
		rest := strings.TrimSpace(s[closeIdx+1:])
		if rest != "" && !strings.HasPrefix(rest, "#") {
			return "", fmt.Errorf("unexpected trailing characters after literal string")
		}
		return s[1:closeIdx], nil
	}
	if hash := strings.IndexByte(s, '#'); hash >= 0 {
		s = s[:hash]
	}
	return strings.TrimSpace(s), nil
}

func parseTOMLStringList(raw string) ([]string, error) {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "[") {
		val, err := parseTOMLValue(s)
		if err != nil {
			return nil, err
		}
		return splitCommaList(val), nil
	}
	inDouble := false
	inSingle := false
	escaped := false
	closeIdx := -1
	for i := 1; i < len(s); i++ {
		ch := s[i]
		if inDouble {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if ch == '\'' {
				inSingle = false
			}
			continue
		}
		switch ch {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case ']':
			closeIdx = i
		}
		if closeIdx >= 0 {
			break
		}
	}
	if closeIdx < 0 {
		return nil, fmt.Errorf("unterminated array")
	}
	rest := strings.TrimSpace(s[closeIdx+1:])
	if rest != "" && !strings.HasPrefix(rest, "#") {
		return nil, fmt.Errorf("unexpected trailing characters after array")
	}
	inner := strings.TrimSpace(s[1:closeIdx])
	if inner == "" {
		return nil, nil
	}
	var out []string
	var cur strings.Builder
	inDouble = false
	inSingle = false
	escaped = false
	flush := func() error {
		tok := strings.TrimSpace(cur.String())
		cur.Reset()
		if tok == "" {
			return nil
		}
		val, err := parseTOMLValue(tok)
		if err != nil {
			return err
		}
		if val != "" {
			out = append(out, val)
		}
		return nil
	}
	for i := 0; i < len(inner); i++ {
		ch := inner[i]
		if inDouble {
			cur.WriteByte(ch)
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			cur.WriteByte(ch)
			if ch == '\'' {
				inSingle = false
			}
			continue
		}
		switch ch {
		case '"':
			inDouble = true
			cur.WriteByte(ch)
		case '\'':
			inSingle = true
			cur.WriteByte(ch)
		case ',':
			if err := flush(); err != nil {
				return nil, err
			}
		default:
			cur.WriteByte(ch)
		}
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return out, nil
}

func splitCommaList(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
