package pipeline

import (
	"net/url"
	"regexp"
	"strconv"
	"time"

	"github.com/webtile-oss/search/internal/engine"
)

// Many engines (mwmbl, marginalia) return no dates, while blogs and news sites put the publish
// date in the URL path (/2024/06/17/slug, /2024/06/slug, /blog/2024-06-17-slug). These patterns
// fill PublishedAt for undated hits; the hit's structured "dateSource" says "url".
var (
	urlDateYMD = regexp.MustCompile(`(?:^|/)((?:19|20)\d\d)[/-](0[1-9]|1[0-2])[/-](0[1-9]|[12]\d|3[01])(?:[/-]|$)`)
	urlDateYM  = regexp.MustCompile(`(?:^|/)((?:19|20)\d\d)/(0[1-9]|1[0-2])(?:/|$)`)
)

// dateFromURL returns an RFC 3339 date taken from rawURL's path, or ok=false.
func dateFromURL(rawURL string, now time.Time) (string, bool) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", false
	}
	y, m, d := 0, 0, 1
	if sm := urlDateYMD.FindStringSubmatch(u.Path); sm != nil {
		y, _ = strconv.Atoi(sm[1])
		m, _ = strconv.Atoi(sm[2])
		d, _ = strconv.Atoi(sm[3])
	} else if sm := urlDateYM.FindStringSubmatch(u.Path); sm != nil {
		y, _ = strconv.Atoi(sm[1])
		m, _ = strconv.Atoi(sm[2])
	} else {
		return "", false
	}
	if y < 1995 || y > now.Year()+1 {
		return "", false
	}
	t := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
	if t.Day() != d || t.After(now.AddDate(0, 0, 2)) {
		return "", false // invalid day (2026-02-31) or a future date
	}
	return t.Format(time.RFC3339), true
}

// fillURLDates sets PublishedAt from URL paths on hits that have none.
func fillURLDates(hits []engine.RawHit, now time.Time) {
	for i := range hits {
		if hits[i].PublishedAt != "" {
			continue
		}
		if d, ok := dateFromURL(hits[i].URL, now); ok {
			hits[i].PublishedAt = d
			if hits[i].Structured == nil {
				hits[i].Structured = map[string]any{}
			}
			hits[i].Structured["dateSource"] = "url"
		}
	}
}
