package feeds

import "strings"

// techPack lists curated, zero-key, direct-URL open technology and engineering feeds.
// None use encrypted redirect wrappers, CAPTCHA gates, or restrictive NC licenses.
var techPack = []FeedSource{
	{
		Name:     "Lobsters",
		URL:      "https://lobste.rs/rss",
		Tags:     []string{"tech", "programming", "systems"},
		Vertical: "news",
	},
	{
		Name:     "The Go Blog",
		URL:      "https://go.dev/blog/feed.atom",
		Tags:     []string{"go", "golang", "engineering"},
		Vertical: "news",
	},
	{
		Name:     "Rust Blog",
		URL:      "https://blog.rust-lang.org/feed.xml",
		Tags:     []string{"rust", "systems", "releases"},
		Vertical: "news",
	},
	{
		Name:     "GitHub Blog",
		URL:      "https://github.blog/feed/",
		Tags:     []string{"github", "devtools", "engineering"},
		Vertical: "news",
	},
	{
		Name:     "Cloudflare Blog",
		URL:      "https://blog.cloudflare.com/rss/",
		Tags:     []string{"networking", "security", "infrastructure"},
		Vertical: "news",
	},
	{
		Name:     "Kubernetes Blog",
		URL:      "https://kubernetes.io/feed.xml",
		Tags:     []string{"kubernetes", "cloud", "infrastructure"},
		Vertical: "news",
	},
	{
		Name:     "LWN.net",
		URL:      "https://lwn.net/headlines/newrss",
		Tags:     []string{"linux", "kernel", "opensource"},
		Vertical: "news",
	},
	{
		Name:     "Hugging Face Blog",
		URL:      "https://huggingface.co/blog/feed.xml",
		Tags:     []string{"ai", "ml", "opensource"},
		Vertical: "news",
	},
	{
		Name:     "Simon Willison",
		URL:      "https://simonwillison.net/atom/everything/",
		Tags:     []string{"ai", "llm", "engineering"},
		Vertical: "news",
	},
	{
		Name:     "DEV Community",
		URL:      "https://dev.to/feed",
		Tags:     []string{"programming", "web", "devtools"},
		Vertical: "news",
	},
}

// worldPack lists curated, zero-key, direct-URL general and science/tech news wire feeds.
var worldPack = []FeedSource{
	{
		Name:     "BBC News",
		URL:      "https://feeds.bbci.co.uk/news/rss.xml",
		Tags:     []string{"world", "news"},
		Vertical: "news",
	},
	{
		Name:     "NPR News",
		URL:      "https://feeds.npr.org/1001/rss.xml",
		Tags:     []string{"world", "news"},
		Vertical: "news",
	},
	{
		Name:     "The Guardian World",
		URL:      "https://www.theguardian.com/world/rss",
		Tags:     []string{"world", "news"},
		Vertical: "news",
	},
	{
		Name:     "Ars Technica",
		URL:      "https://feeds.arstechnica.com/arstechnica/index",
		Tags:     []string{"tech", "science", "news"},
		Vertical: "news",
	},
}

// ValidPackSpec reports whether spec is empty, "none"/"off", or a valid pack name
// (or comma-separated combination of "tech", "world", "all").
func ValidPackSpec(spec string) bool {
	s := strings.ToLower(strings.TrimSpace(spec))
	if s == "" || s == "none" || s == "off" {
		return true
	}
	parts := splitCommaList(s)
	if len(parts) == 0 {
		return true
	}
	for _, p := range parts {
		switch p {
		case "tech", "world", "all", "none", "off":
		default:
			return false
		}
	}
	return true
}

// PackFeeds resolves spec (e.g. "tech", "world", "all", or "tech,world") into a copy of
// curated FeedSources. Returns nil, true for "", "none", or "off"; returns nil, false if invalid.
func PackFeeds(spec string) ([]FeedSource, bool) {
	s := strings.ToLower(strings.TrimSpace(spec))
	if s == "" || s == "none" || s == "off" {
		return nil, true
	}
	var out []FeedSource
	for _, part := range splitCommaList(s) {
		switch part {
		case "none", "off":
		case "tech":
			out = append(out, cloneSources(techPack)...)
		case "world":
			out = append(out, cloneSources(worldPack)...)
		case "all":
			out = append(out, cloneSources(techPack)...)
			out = append(out, cloneSources(worldPack)...)
		default:
			return nil, false
		}
	}
	return DedupeSources(out), true
}

func cloneSources(in []FeedSource) []FeedSource {
	out := make([]FeedSource, len(in))
	for i, s := range in {
		s.Tags = append([]string(nil), s.Tags...)
		out[i] = s
	}
	return out
}
