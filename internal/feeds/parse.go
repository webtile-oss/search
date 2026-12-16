package feeds

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxParsedTitleRunes   = 300
	maxParsedSummaryRunes = 2000
	maxItemCategories     = 16
)

// ParseFeed parses an RSS 2.0, RSS 1.0/RDF, or Atom 1.0 XML document into normalized Items.
// It uses stdlib encoding/xml in tolerant mode to handle common real-world feed quirks safely.
func ParseFeed(data []byte, src FeedSource) (feedTitle string, items []Item, err error) {
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF}))
	if len(trimmed) == 0 {
		return "", nil, errors.New("empty feed body")
	}

	var baseURL *url.URL
	if raw := strings.TrimSpace(src.URL); raw != "" {
		if u, parseErr := url.Parse(raw); parseErr == nil && u.Host != "" && (strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https")) {
			baseURL = u
		}
	}

	dec := xml.NewDecoder(bytes.NewReader(trimmed))
	dec.Strict = false
	dec.Entity = xml.HTMLEntity
	dec.CharsetReader = feedCharsetReader

	var rootKind string
	for {
		tok, tokErr := dec.Token()
		if errors.Is(tokErr, io.EOF) {
			break
		}
		if tokErr != nil {
			if len(items) > 0 {
				break
			}
			return "", nil, fmt.Errorf("parse feed XML: %w", tokErr)
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		local := strings.ToLower(se.Name.Local)
		switch local {
		case "rss", "rdf":
			rootKind = "rss"
		case "feed":
			rootKind = "atom"
		default:
			return "", nil, fmt.Errorf("unsupported feed root element <%s>", se.Name.Local)
		}
		break
	}

	if rootKind == "" {
		return "", nil, errors.New("feed XML missing root element")
	}

	seenURLs := make(map[string]struct{})
	switch rootKind {
	case "rss":
		feedTitle, items, err = decodeRSS(dec, src, baseURL, seenURLs)
	case "atom":
		feedTitle, items, err = decodeAtom(dec, src, baseURL, seenURLs)
	}
	if err != nil && len(items) == 0 {
		return "", nil, err
	}
	if feedTitle == "" {
		feedTitle = strings.TrimSpace(src.Name)
	}
	for i := range items {
		if items[i].FeedName == "" {
			items[i].FeedName = feedTitle
		}
	}
	return feedTitle, items, nil
}

func decodeRSS(dec *xml.Decoder, src FeedSource, baseURL *url.URL, seenURLs map[string]struct{}) (string, []Item, error) {
	var feedTitle string
	var items []Item
	inChannel := false
	channelDepth := 0

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if len(items) > 0 {
				return feedTitle, items, nil
			}
			return feedTitle, nil, fmt.Errorf("decode RSS XML: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			local := strings.ToLower(t.Name.Local)
			if local == "channel" {
				inChannel = true
				channelDepth = 1
				continue
			}
			if local == "item" {
				if len(items) >= MaxItemsPerFeed {
					_ = dec.Skip()
					continue
				}
				if item, ok := parseRSSItem(dec, src, baseURL); ok {
					if _, dup := seenURLs[item.URL]; !dup {
						seenURLs[item.URL] = struct{}{}
						items = append(items, item)
					}
				}
				continue
			}
			if inChannel {
				if channelDepth == 1 && local == "title" && feedTitle == "" {
					if txt, readErr := readElementText(dec); readErr == nil {
						feedTitle = cleanText(txt, maxParsedTitleRunes)
					}
					continue
				}
				channelDepth++
			}
		case xml.EndElement:
			if inChannel {
				channelDepth--
				if channelDepth <= 0 {
					inChannel = false
					channelDepth = 0
				}
			}
		}
	}
	return feedTitle, items, nil
}

func parseRSSItem(dec *xml.Decoder, src FeedSource, baseURL *url.URL) (Item, bool) {
	var (
		title      string
		link       string
		atomLink   string
		guid       string
		guidPerma  = true
		desc       string
		encoded    string
		pubDate    string
		dcDate     string
		author     string
		dcCreator  string
		categories []string
	)

	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			local := strings.ToLower(t.Name.Local)
			space := strings.ToLower(t.Name.Space)
			switch {
			case local == "title" && title == "":
				txt, _ := readElementText(dec)
				title = txt
			case local == "link":
				href := attrValue(t.Attr, "href")
				rel := strings.ToLower(attrValue(t.Attr, "rel"))
				txt, _ := readElementText(dec)
				txt = strings.TrimSpace(txt)
				if txt != "" && link == "" {
					link = txt
				} else if href != "" && (rel == "" || rel == "alternate") && atomLink == "" {
					atomLink = strings.TrimSpace(href)
				}
			case local == "guid" && guid == "":
				if strings.EqualFold(attrValue(t.Attr, "ispermalink"), "false") {
					guidPerma = false
				}
				txt, _ := readElementText(dec)
				guid = strings.TrimSpace(txt)
			case local == "description" && desc == "":
				txt, _ := readElementText(dec)
				desc = txt
			case (local == "encoded" || (local == "content" && strings.Contains(space, "content"))) && encoded == "":
				txt, _ := readElementText(dec)
				encoded = txt
			case local == "pubdate" && pubDate == "":
				txt, _ := readElementText(dec)
				pubDate = strings.TrimSpace(txt)
			case (local == "date" || local == "published" || local == "updated") && dcDate == "":
				txt, _ := readElementText(dec)
				dcDate = strings.TrimSpace(txt)
			case local == "author" && author == "":
				txt, _ := readElementText(dec)
				author = cleanText(txt, 160)
			case local == "creator" && dcCreator == "":
				txt, _ := readElementText(dec)
				dcCreator = cleanText(txt, 160)
			case local == "category":
				txt, _ := readElementText(dec)
				if len(categories) < maxItemCategories {
					if cat := cleanText(txt, 80); cat != "" {
						categories = appendUniqueString(categories, cat)
					}
				}
			default:
				_ = dec.Skip()
			}
		case xml.EndElement:
			if strings.EqualFold(t.Name.Local, "item") {
				goto done
			}
		}
	}

done:
	rawURL := link
	if rawURL == "" {
		rawURL = atomLink
	}
	if rawURL == "" && guidPerma {
		rawURL = guid
	}
	cleanURL := resolveFeedURL(rawURL, baseURL)
	cleanTitle := cleanText(stripHTML(title), maxParsedTitleRunes)
	if cleanURL == "" || cleanTitle == "" {
		return Item{}, false
	}

	summary := cleanText(stripHTML(desc), maxParsedSummaryRunes)
	if summary == "" {
		summary = cleanText(stripHTML(encoded), maxParsedSummaryRunes)
	}
	if author == "" {
		author = dcCreator
	}
	var pub time.Time
	if pubDate != "" {
		pub = ParseFeedTime(pubDate)
	}
	if pub.IsZero() && dcDate != "" {
		pub = ParseFeedTime(dcDate)
	}

	return Item{
		FeedName:    strings.TrimSpace(src.Name),
		FeedURL:     strings.TrimSpace(src.URL),
		FeedTags:    append([]string(nil), src.Tags...),
		FeedLicense: strings.TrimSpace(src.License),
		Vertical:    normalizeFeedVertical(src.Vertical),
		ID:          guid,
		URL:         cleanURL,
		Title:       cleanTitle,
		Summary:     summary,
		Author:      author,
		Categories:  categories,
		PublishedAt: pub,
	}, true
}

func decodeAtom(dec *xml.Decoder, src FeedSource, baseURL *url.URL, seenURLs map[string]struct{}) (string, []Item, error) {
	var feedTitle string
	var items []Item

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if len(items) > 0 {
				return feedTitle, items, nil
			}
			return feedTitle, nil, fmt.Errorf("decode Atom XML: %w", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		local := strings.ToLower(se.Name.Local)
		switch local {
		case "title":
			if feedTitle == "" {
				if txt, readErr := readElementText(dec); readErr == nil {
					feedTitle = cleanText(stripHTML(txt), maxParsedTitleRunes)
				}
			} else {
				_ = dec.Skip()
			}
		case "entry":
			if len(items) >= MaxItemsPerFeed {
				_ = dec.Skip()
				continue
			}
			if item, ok := parseAtomEntry(dec, src, baseURL); ok {
				if _, dup := seenURLs[item.URL]; !dup {
					seenURLs[item.URL] = struct{}{}
					items = append(items, item)
				}
			}
		default:
			_ = dec.Skip()
		}
	}
	return feedTitle, items, nil
}

func parseAtomEntry(dec *xml.Decoder, src FeedSource, baseURL *url.URL) (Item, bool) {
	var (
		id           string
		title        string
		bestLink     string
		bestLinkPrio int
		summary      string
		content      string
		published    string
		updated      string
		author       string
		categories   []string
	)

	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			local := strings.ToLower(t.Name.Local)
			switch local {
			case "id":
				txt, _ := readElementText(dec)
				if id == "" {
					id = strings.TrimSpace(txt)
				}
			case "title":
				txt, _ := readElementText(dec)
				if title == "" {
					title = txt
				}
			case "link":
				href := strings.TrimSpace(attrValue(t.Attr, "href"))
				rel := strings.ToLower(strings.TrimSpace(attrValue(t.Attr, "rel")))
				typ := strings.ToLower(strings.TrimSpace(attrValue(t.Attr, "type")))
				_ = dec.Skip()
				if href != "" {
					if prio := atomLinkPriority(rel, typ); prio > bestLinkPrio {
						bestLink = href
						bestLinkPrio = prio
					}
				}
			case "summary":
				txt, _ := readElementText(dec)
				if summary == "" {
					summary = txt
				}
			case "content":
				txt, _ := readElementText(dec)
				if content == "" {
					content = txt
				}
			case "published":
				txt, _ := readElementText(dec)
				if published == "" {
					published = strings.TrimSpace(txt)
				}
			case "updated":
				txt, _ := readElementText(dec)
				if updated == "" {
					updated = strings.TrimSpace(txt)
				}
			case "author":
				name := parseAtomAuthor(dec)
				if author == "" && name != "" {
					author = name
				}
			case "category":
				label := strings.TrimSpace(attrValue(t.Attr, "label"))
				term := strings.TrimSpace(attrValue(t.Attr, "term"))
				_ = dec.Skip()
				val := label
				if val == "" {
					val = term
				}
				if val != "" && len(categories) < maxItemCategories {
					if cat := cleanText(val, 80); cat != "" {
						categories = appendUniqueString(categories, cat)
					}
				}
			default:
				_ = dec.Skip()
			}
		case xml.EndElement:
			if strings.EqualFold(t.Name.Local, "entry") {
				goto done
			}
		}
	}

done:
	rawURL := bestLink
	if rawURL == "" {
		rawURL = id
	}
	cleanURL := resolveFeedURL(rawURL, baseURL)
	cleanTitle := cleanText(stripHTML(title), maxParsedTitleRunes)
	if cleanURL == "" || cleanTitle == "" {
		return Item{}, false
	}

	cleanSummary := cleanText(stripHTML(summary), maxParsedSummaryRunes)
	if cleanSummary == "" {
		cleanSummary = cleanText(stripHTML(content), maxParsedSummaryRunes)
	}

	var pub time.Time
	if published != "" {
		pub = ParseFeedTime(published)
	}
	if pub.IsZero() && updated != "" {
		pub = ParseFeedTime(updated)
	}

	return Item{
		FeedName:    strings.TrimSpace(src.Name),
		FeedURL:     strings.TrimSpace(src.URL),
		FeedTags:    append([]string(nil), src.Tags...),
		FeedLicense: strings.TrimSpace(src.License),
		Vertical:    normalizeFeedVertical(src.Vertical),
		ID:          id,
		URL:         cleanURL,
		Title:       cleanTitle,
		Summary:     cleanSummary,
		Author:      author,
		Categories:  categories,
		PublishedAt: pub,
	}, true
}

func parseAtomAuthor(dec *xml.Decoder) string {
	var name string
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if strings.EqualFold(t.Name.Local, "name") && name == "" {
				txt, _ := readElementText(dec)
				name = cleanText(txt, 160)
			} else {
				_ = dec.Skip()
			}
		case xml.EndElement:
			if strings.EqualFold(t.Name.Local, "author") {
				return name
			}
		}
	}
	return name
}

func atomLinkPriority(rel, typ string) int {
	switch rel {
	case "", "alternate":
		if typ == "" || strings.Contains(typ, "html") {
			return 3
		}
		return 2
	default:
		return 0
	}
}

// readElementText reads all character data inside the currently opened element,
// including nested XHTML elements while skipping <script> and <style> subtrees.
func readElementText(dec *xml.Decoder) (string, error) {
	var b strings.Builder
	depth := 1
	skipDepth := 0
	for depth > 0 {
		tok, err := dec.Token()
		if err != nil {
			return b.String(), err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			local := strings.ToLower(t.Name.Local)
			if skipDepth > 0 || local == "script" || local == "style" {
				skipDepth++
			} else if b.Len() > 0 {
				b.WriteByte(' ')
			}
		case xml.EndElement:
			if skipDepth > 0 {
				skipDepth--
			}
			depth--
		case xml.CharData:
			if skipDepth == 0 && b.Len() < maxParsedSummaryRunes*8 {
				b.Write(t)
			}
		}
	}
	return b.String(), nil
}

func attrValue(attrs []xml.Attr, name string) string {
	for _, a := range attrs {
		if strings.EqualFold(a.Name.Local, name) {
			return a.Value
		}
	}
	return ""
}

func resolveFeedURL(raw string, base *url.URL) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	if !u.IsAbs() {
		if base == nil || u.Scheme != "" {
			return ""
		}
		u = base.ResolveReference(u)
	}
	if u.User != nil || u.Host == "" {
		return ""
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return ""
	}
	return u.String()
}

func normalizeFeedVertical(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "web":
		return "web"
	default:
		return "news"
	}
}

func appendUniqueString(dst []string, val string) []string {
	for _, existing := range dst {
		if strings.EqualFold(existing, val) {
			return dst
		}
	}
	return append(dst, val)
}

// stripHTML removes HTML tags (including script/style blocks) and unescapes HTML entities.
func stripHTML(s string) string {
	if s == "" {
		return ""
	}
	// Strip script/style blocks case-insensitively before tag removal.
	lower := strings.ToLower(s)
	var noScripts strings.Builder
	noScripts.Grow(len(s))
	for i := 0; i < len(s); {
		if lower[i] == '<' {
			if strings.HasPrefix(lower[i:], "<script") {
				if end := strings.Index(lower[i:], "</script>"); end >= 0 {
					i += end + len("</script>")
					noScripts.WriteByte(' ')
					continue
				}
				break
			}
			if strings.HasPrefix(lower[i:], "<style") {
				if end := strings.Index(lower[i:], "</style>"); end >= 0 {
					i += end + len("</style>")
					noScripts.WriteByte(' ')
					continue
				}
				break
			}
		}
		noScripts.WriteByte(s[i])
		i++
	}
	cleaned := noScripts.String()

	var b strings.Builder
	b.Grow(len(cleaned))
	inTag := false
	for i := 0; i < len(cleaned); i++ {
		c := cleaned[i]
		if !inTag && c == '<' && isHTMLTagStart(cleaned, i) {
			inTag = true
			continue
		}
		if inTag && c == '>' {
			inTag = false
			b.WriteByte(' ')
			continue
		}
		if !inTag {
			b.WriteByte(c)
		}
	}
	return html.UnescapeString(b.String())
}

func isHTMLTagStart(s string, idx int) bool {
	if idx+1 >= len(s) {
		return false
	}
	next := s[idx+1]
	return (next >= 'a' && next <= 'z') || (next >= 'A' && next <= 'Z') || next == '/' || next == '!' || next == '?'
}

func cleanText(s string, maxRunes int) string {
	collapsed := strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if maxRunes <= 0 || utf8.RuneCountInString(collapsed) <= maxRunes {
		return collapsed
	}
	runes := []rune(collapsed)
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return strings.TrimSpace(string(runes[:maxRunes-3])) + "..."
}

var feedDateLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	time.RFC1123Z,
	time.RFC1123,
	"Mon, 2 Jan 2006 15:04:05 -0700",
	"Mon, 2 Jan 2006 15:04:05 MST",
	"Mon, 02 Jan 2006 15:04:05 -07:00",
	"Mon, 2 Jan 2006 15:04:05 -07:00",
	"2 Jan 2006 15:04:05 -0700",
	"2 Jan 2006 15:04:05 MST",
	"02 Jan 2006 15:04:05 -0700",
	"02 Jan 2006 15:04:05 MST",
	time.RFC822Z,
	time.RFC822,
	"2006-01-02T15:04:05-0700",
	"2006-01-02T15:04:05",
	"2006-01-02 15:04:05 -0700",
	"2006-01-02 15:04:05 MST",
	"2006-01-02 15:04:05Z07:00",
	"2006-01-02 15:04:05",
	"2006-01-02",
}

var tzOffsets = map[string]string{
	"GMT":  "+0000",
	"UTC":  "+0000",
	"UT":   "+0000",
	"EST":  "-0500",
	"EDT":  "-0400",
	"CST":  "-0600",
	"CDT":  "-0500",
	"MST":  "-0700",
	"MDT":  "-0600",
	"PST":  "-0800",
	"PDT":  "-0700",
	"CET":  "+0100",
	"CEST": "+0200",
}

// ParseFeedTime parses common RSS 2.0 and Atom 1.0 timestamp strings into UTC time.Time.
// Returns zero time.Time if raw cannot be parsed.
func ParseFeedTime(raw string) time.Time {
	s := strings.Join(strings.Fields(strings.TrimSpace(raw)), " ")
	if s == "" {
		return time.Time{}
	}
	// Replace trailing named timezone abbreviation (e.g. "EST", "PST", "GMT") with its numeric offset
	// first so Go's time.Parse does not treat unknown local abbreviations as offset 0.
	if sp := strings.LastIndexByte(s, ' '); sp > 0 {
		tz := strings.ToUpper(s[sp+1:])
		if off, ok := tzOffsets[tz]; ok {
			normalized := s[:sp+1] + off
			for _, layout := range feedDateLayouts {
				if t, err := time.Parse(layout, normalized); err == nil {
					return t.UTC()
				}
			}
		}
	}
	for _, layout := range feedDateLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func feedCharsetReader(charset string, input io.Reader) (io.Reader, error) {
	switch strings.ToLower(strings.TrimSpace(charset)) {
	case "", "utf-8", "utf8", "us-ascii", "ascii":
		return input, nil
	case "iso-8859-1", "latin1", "latin-1", "windows-1252", "cp1252":
		return &latin1Reader{r: input}, nil
	default:
		return nil, fmt.Errorf("unsupported XML charset %q", charset)
	}
}

type latin1Reader struct {
	r   io.Reader
	buf []byte
}

func (l *latin1Reader) Read(p []byte) (int, error) {
	if len(l.buf) > 0 {
		n := copy(p, l.buf)
		l.buf = l.buf[n:]
		return n, nil
	}
	if len(p) == 0 {
		return 0, nil
	}
	raw := make([]byte, max(len(p)/2, 1))
	n, err := l.r.Read(raw)
	if n == 0 {
		return 0, err
	}
	var out bytes.Buffer
	out.Grow(n * 2)
	for _, b := range raw[:n] {
		out.WriteRune(rune(b))
	}
	encoded := out.Bytes()
	copied := copy(p, encoded)
	if copied < len(encoded) {
		l.buf = append(l.buf[:0], encoded[copied:]...)
	}
	return copied, err
}
