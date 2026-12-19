package pipeline

import (
	"testing"
	"time"

	"github.com/webtile-oss/search/internal/engine"
)

func TestDateFromURL(t *testing.T) {
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	cases := map[string]string{
		"https://www.blendernation.com/2024/06/17/liquifeel/": "2024-06-17T00:00:00Z",
		"https://example.com/blog/2023-11-05-release-notes":   "2023-11-05T00:00:00Z",
		"https://lwn.net/Articles/2025/03/":                   "2025-03-01T00:00:00Z",
		"https://example.com/news/2026/12/18/today":           "2026-12-18T00:00:00Z",
		"https://example.com/img/1920/1080/wallpaper":         "",
		"https://example.com/2026/02/31/bad-day":              "",
		"https://example.com/2027/06/01/future":               "",
		"https://example.com/v2024/12/":                       "",
		"https://pkg.go.dev/golang.org/x/sync/errgroup":       "",
		"https://example.com/?date=2024/06/17":                "",
	}
	for in, want := range cases {
		got, ok := dateFromURL(in, now)
		if got != want || ok != (want != "") {
			t.Errorf("dateFromURL(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
}

func TestFillURLDatesKeepsEngineDates(t *testing.T) {
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	hits := []engine.RawHit{
		{URL: "https://example.com/2024/06/17/a"},
		{URL: "https://example.com/2024/06/17/b", PublishedAt: "2025-01-02T00:00:00Z"},
	}
	fillURLDates(hits, now)
	if hits[0].PublishedAt != "2024-06-17T00:00:00Z" || hits[0].Structured["dateSource"] != "url" {
		t.Errorf("hit 0 = %+v", hits[0])
	}
	if hits[1].PublishedAt != "2025-01-02T00:00:00Z" || hits[1].Structured != nil {
		t.Errorf("engine date overwritten: %+v", hits[1])
	}
}
