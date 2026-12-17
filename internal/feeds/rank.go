package feeds

import (
	"math"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	bm25K1           = 1.2
	bm25B            = 0.75
	titleFieldWeight = 2.5
	bodyFieldWeight  = 1.0
	metaFieldWeight  = 0.8
)

var stopWords = map[string]bool{
	"a": true, "about": true, "an": true, "and": true, "are": true, "as": true,
	"at": true, "be": true, "by": true, "can": true, "do": true, "does": true,
	"for": true, "from": true, "how": true, "in": true, "into": true, "is": true,
	"it": true, "its": true, "of": true, "on": true, "or": true, "that": true,
	"the": true, "this": true, "to": true, "was": true, "were": true, "what": true,
	"when": true, "where": true, "which": true, "who": true, "why": true, "with": true,
}

// SearchOptions configures local deterministic BM25 + recency ranking over cached feed items.
type SearchOptions struct {
	MaxResults int
	Cutoff     time.Time // Zero disables time-range filtering.
	Now        time.Time
	Vertical   string // Optional filter: "web" limits to vertical=="web" feeds; empty or "news" searches all feeds.
}

type docStats struct {
	itemIdx int
	docLen  float64
	tfOff   int
	matched int
}

type indexPosting struct {
	docIdx int
	tf     float64
}

type indexedDoc struct {
	item       Item
	normVert   string
	docLen     float64
	lowerTitle string
	lowerSum   string
}

// Index is an immutable pre-tokenized inverted BM25 index over a snapshot of feed items.
// It is safe for concurrent read-only queries with zero per-query document re-tokenization.
type Index struct {
	docs     []indexedDoc
	postings map[string][]indexPosting
	totalLen float64
}

// BuildIndex pre-tokenizes items once into an in-memory inverted index for fast BM25 queries.
func BuildIndex(items []Item) *Index {
	idx := &Index{
		docs:     make([]indexedDoc, 0, len(items)),
		postings: make(map[string][]indexPosting, len(items)*8),
	}
	tfScratch := make(map[string]float64, 64)
	for i := range items {
		it := items[i]
		clear(tfScratch)
		var docLen float64
		scanField := func(text string, weight float64) {
			forEachToken(text, func(tok []byte) {
				docLen += weight
				tfScratch[string(tok)] += weight
			})
		}
		scanField(it.Title, titleFieldWeight)
		scanField(it.Summary, bodyFieldWeight)
		scanField(it.FeedName, metaFieldWeight)
		for _, tag := range it.FeedTags {
			scanField(tag, metaFieldWeight)
		}
		for _, cat := range it.Categories {
			scanField(cat, metaFieldWeight)
		}
		if docLen == 0 {
			continue
		}
		docID := len(idx.docs)
		idx.docs = append(idx.docs, indexedDoc{
			item:       it,
			normVert:   normalizeFeedVertical(it.Vertical),
			docLen:     docLen,
			lowerTitle: strings.ToLower(it.Title),
			lowerSum:   strings.ToLower(it.Summary),
		})
		idx.totalLen += docLen
		for term, tf := range tfScratch {
			idx.postings[term] = append(idx.postings[term], indexPosting{docIdx: docID, tf: tf})
		}
	}
	return idx
}

// Len returns the number of indexed feed documents.
func (idx *Index) Len() int {
	if idx == nil {
		return 0
	}
	return len(idx.docs)
}

// Rank executes fielded Okapi BM25 + phrase coverage + recency ranking against the pre-built Index.
func (idx *Index) Rank(query string, opts SearchOptions) []ScoredItem {
	if idx == nil || len(idx.docs) == 0 {
		return nil
	}
	qTerms := extractQueryTerms(query)
	if len(qTerms) == 0 {
		return nil
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	maxRes := opts.MaxResults
	if maxRes <= 0 {
		maxRes = 10
	}
	wantPhrase := strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(query)), " "))
	usePhrase := len(qTerms) >= 2 && len(wantPhrase) >= 4
	vertFilter := strings.ToLower(strings.TrimSpace(opts.Vertical))
	hasFilter := vertFilter == "web" || !opts.Cutoff.IsZero()

	eligibleCount := len(idx.docs)
	totalLen := idx.totalLen
	var eligible []bool
	if hasFilter {
		eligible = make([]bool, len(idx.docs))
		eligibleCount = 0
		totalLen = 0
		for i := range idx.docs {
			d := &idx.docs[i]
			if vertFilter == "web" && d.normVert != "web" {
				continue
			}
			if !opts.Cutoff.IsZero() && !d.item.PublishedAt.IsZero() && d.item.PublishedAt.Before(opts.Cutoff) {
				continue
			}
			eligible[i] = true
			eligibleCount++
			totalLen += d.docLen
		}
		if eligibleCount == 0 {
			return nil
		}
	}

	avgDL := totalLen / float64(eligibleCount)
	if avgDL <= 0 {
		avgDL = 1
	}

	m := len(qTerms)
	type accum struct {
		bm25    float64
		matched int
	}
	scores := make(map[int]accum, 32)

	for _, qt := range qTerms {
		plist := idx.postings[qt]
		if len(plist) == 0 {
			continue
		}
		df := 0
		if !hasFilter {
			df = len(plist)
		} else {
			for _, p := range plist {
				if eligible[p.docIdx] {
					df++
				}
			}
		}
		if df == 0 {
			continue
		}
		docFreq := float64(df)
		idf := math.Log(1.0 + (float64(eligibleCount)-docFreq+0.5)/(docFreq+0.5))
		for _, p := range plist {
			if hasFilter && !eligible[p.docIdx] {
				continue
			}
			lenNorm := bm25K1 * (1.0 - bm25B + bm25B*(idx.docs[p.docIdx].docLen/avgDL))
			denom := p.tf + lenNorm
			if denom <= 0 {
				continue
			}
			cur := scores[p.docIdx]
			cur.bm25 += idf * (p.tf * (bm25K1 + 1.0)) / denom
			cur.matched++
			scores[p.docIdx] = cur
		}
	}
	if len(scores) == 0 {
		return nil
	}

	scored := make([]ScoredItem, 0, len(scores))
	for docID, acc := range scores {
		if acc.bm25 <= 0 {
			continue
		}
		d := &idx.docs[docID]
		coverage := float64(acc.matched) / float64(m)
		score := acc.bm25 * (0.65 + 0.35*coverage)
		if usePhrase && acc.matched == m {
			if strings.Contains(d.lowerTitle, wantPhrase) {
				score *= 1.20
			} else if strings.Contains(d.lowerSum, wantPhrase) {
				score *= 1.08
			}
		}
		recency := 0.70
		if !d.item.PublishedAt.IsZero() {
			ageDays := now.UTC().Sub(d.item.PublishedAt.UTC()).Hours() / 24.0
			if ageDays < 0 {
				ageDays = 0
			}
			recency = 0.50 + 0.50/(1.0+ageDays/14.0)
		}
		score *= recency
		scored = append(scored, ScoredItem{Item: d.item, Score: score})
	}
	if len(scored) == 0 {
		return nil
	}
	sort.SliceStable(scored, func(i, j int) bool {
		if scored[i].Score != scored[j].Score {
			return scored[i].Score > scored[j].Score
		}
		if !scored[i].Item.PublishedAt.Equal(scored[j].Item.PublishedAt) {
			return scored[i].Item.PublishedAt.After(scored[j].Item.PublishedAt)
		}
		return scored[i].Item.URL < scored[j].Item.URL
	})
	if len(scored) > maxRes {
		scored = scored[:maxRes]
	}
	return scored
}

// RankItems scores items against query using deterministic fielded Okapi BM25
// (title 2.5x, summary 1.0x, feed name/tags/categories 0.8x) combined with
// phrase coverage and bounded recency decay.
func RankItems(query string, items []Item, opts SearchOptions) []ScoredItem {
	qTerms := extractQueryTerms(query)
	if len(qTerms) == 0 || len(items) == 0 {
		return nil
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	maxRes := opts.MaxResults
	if maxRes <= 0 {
		maxRes = 10
	}
	wantPhrase := strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(query)), " "))
	usePhrase := len(qTerms) >= 2 && len(wantPhrase) >= 4
	vertFilter := strings.ToLower(strings.TrimSpace(opts.Vertical))

	m := len(qTerms)
	qIndex := make(map[string]int, m)
	for i, qt := range qTerms {
		qIndex[qt] = i
	}

	df := make([]int, m)
	docs := make([]docStats, 0, len(items))
	tfScratch := make([]float64, m)
	// Flat TF storage only for documents that match at least one query term.
	var matchedTFs []float64
	var totalLen float64
	eligibleCount := 0

	for idx := range items {
		it := &items[idx]
		if vertFilter == "web" && normalizeFeedVertical(it.Vertical) != "web" {
			continue
		}
		if !opts.Cutoff.IsZero() && !it.PublishedAt.IsZero() && it.PublishedAt.Before(opts.Cutoff) {
			continue
		}

		for k := range tfScratch {
			tfScratch[k] = 0
		}
		var docLen float64
		scanField := func(text string, weight float64) {
			forEachToken(text, func(tok []byte) {
				docLen += weight
				if qi, ok := qIndex[string(tok)]; ok {
					tfScratch[qi] += weight
				}
			})
		}

		scanField(it.Title, titleFieldWeight)
		scanField(it.Summary, bodyFieldWeight)
		scanField(it.FeedName, metaFieldWeight)
		for _, tag := range it.FeedTags {
			scanField(tag, metaFieldWeight)
		}
		for _, cat := range it.Categories {
			scanField(cat, metaFieldWeight)
		}
		if docLen == 0 {
			continue
		}
		eligibleCount++
		totalLen += docLen

		matchedTerms := 0
		for k := 0; k < m; k++ {
			if tfScratch[k] > 0 {
				df[k]++
				matchedTerms++
			}
		}
		if matchedTerms == 0 {
			continue
		}
		off := len(matchedTFs)
		matchedTFs = append(matchedTFs, tfScratch...)
		docs = append(docs, docStats{
			itemIdx: idx,
			docLen:  docLen,
			tfOff:   off,
			matched: matchedTerms,
		})
	}

	if eligibleCount == 0 || len(docs) == 0 {
		return nil
	}
	avgDL := totalLen / float64(eligibleCount)
	if avgDL <= 0 {
		avgDL = 1
	}

	idf := make([]float64, m)
	for k := 0; k < m; k++ {
		if df[k] == 0 {
			continue
		}
		docFreq := float64(df[k])
		idf[k] = math.Log(1.0 + (float64(eligibleCount)-docFreq+0.5)/(docFreq+0.5))
	}

	scored := make([]ScoredItem, 0, len(docs))
	for i := range docs {
		d := &docs[i]
		row := matchedTFs[d.tfOff : d.tfOff+m]
		var bm25 float64
		lenNorm := bm25K1 * (1.0 - bm25B + bm25B*(d.docLen/avgDL))
		for k := 0; k < m; k++ {
			tf := row[k]
			if tf <= 0 {
				continue
			}
			denom := tf + lenNorm
			if denom > 0 {
				bm25 += idf[k] * (tf * (bm25K1 + 1.0)) / denom
			}
		}
		if bm25 <= 0 {
			continue
		}

		it := items[d.itemIdx]
		// Multi-term coverage factor rewards matching more distinct query terms.
		coverage := float64(d.matched) / float64(m)
		score := bm25 * (0.65 + 0.35*coverage)

		// Exact phrase bonus in title or summary (only computed when all terms matched).
		if usePhrase && d.matched == m {
			if strings.Contains(strings.ToLower(it.Title), wantPhrase) {
				score *= 1.20
			} else if strings.Contains(strings.ToLower(it.Summary), wantPhrase) {
				score *= 1.08
			}
		}

		// Gentle bounded recency weighting: today=1.0, 14d=0.75, 30d=0.66, undated=0.70.
		recency := 0.70
		if !it.PublishedAt.IsZero() {
			ageDays := now.UTC().Sub(it.PublishedAt.UTC()).Hours() / 24.0
			if ageDays < 0 {
				ageDays = 0
			}
			recency = 0.50 + 0.50/(1.0+ageDays/14.0)
		}
		score *= recency

		scored = append(scored, ScoredItem{Item: it, Score: score})
	}

	if len(scored) == 0 {
		return nil
	}
	sort.SliceStable(scored, func(i, j int) bool {
		if scored[i].Score != scored[j].Score {
			return scored[i].Score > scored[j].Score
		}
		if !scored[i].Item.PublishedAt.Equal(scored[j].Item.PublishedAt) {
			return scored[i].Item.PublishedAt.After(scored[j].Item.PublishedAt)
		}
		return scored[i].Item.URL < scored[j].Item.URL
	})
	if len(scored) > maxRes {
		scored = scored[:maxRes]
	}
	return scored
}

func extractQueryTerms(query string) []string {
	var raw []string
	forEachToken(query, func(tok []byte) {
		raw = append(raw, string(tok))
	})
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(raw))
	meaningful := make([]string, 0, len(raw))
	for _, tok := range raw {
		if stopWords[tok] {
			continue
		}
		if _, ok := seen[tok]; ok {
			continue
		}
		seen[tok] = struct{}{}
		meaningful = append(meaningful, tok)
	}
	if len(meaningful) > 0 {
		return meaningful
	}
	// Fall back to unique raw tokens if the query contains only stopwords.
	fallback := make([]string, 0, len(raw))
	for _, tok := range raw {
		if _, ok := seen[tok]; ok {
			continue
		}
		seen[tok] = struct{}{}
		fallback = append(fallback, tok)
	}
	return fallback
}

// forEachToken scans lowercase alphanumeric tokens from s with a zero-alloc ASCII fast path.
func forEachToken(s string, emit func(tok []byte)) {
	var buf [64]byte
	n := 0
	var overflow []byte
	flush := func() {
		var tokBytes []byte
		if overflow != nil {
			tokBytes = overflow
			overflow = nil
		} else {
			tokBytes = buf[:n]
		}
		n = 0
		if len(tokBytes) >= 2 || (len(tokBytes) == 1 && tokBytes[0] >= '0' && tokBytes[0] <= '9') {
			emit(tokBytes)
		}
	}
	appendByte := func(b byte) {
		if overflow != nil {
			overflow = append(overflow, b)
			return
		}
		if n < len(buf) {
			buf[n] = b
			n++
			return
		}
		overflow = make([]byte, len(buf)+1, len(buf)*2)
		copy(overflow, buf[:])
		overflow[len(buf)] = b
	}

	var runeBuf [utf8.UTFMax]byte
	for i := 0; i < len(s); {
		b := s[i]
		if b < 0x80 {
			switch {
			case b >= 'a' && b <= 'z':
				appendByte(b)
			case b >= 'A' && b <= 'Z':
				appendByte(b + ('a' - 'A'))
			case b >= '0' && b <= '9':
				appendByte(b)
			default:
				if n > 0 || overflow != nil {
					flush()
				}
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			lr := unicode.ToLower(r)
			rn := utf8.EncodeRune(runeBuf[:], lr)
			for j := 0; j < rn; j++ {
				appendByte(runeBuf[j])
			}
		} else if n > 0 || overflow != nil {
			flush()
		}
		i += size
	}
	if n > 0 || overflow != nil {
		flush()
	}
}
