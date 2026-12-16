package engine

import (
	"strings"
	"testing"

	"github.com/webtile-oss/search/internal/serr"
)

func TestQueryDefaultsAndValidation(t *testing.T) {
	t.Parallel()
	q := Query{Query: "  golang happy eyeballs  "}
	if err := q.ApplyDefaults(); err != nil {
		t.Fatalf("ApplyDefaults failed: %v", err)
	}
	if q.Query != "golang happy eyeballs" || q.Vertical != VerticalAuto || q.MaxResults != 10 || q.MaxSnippetChars != 320 || q.MaxResponseChars != 24000 || q.TimeoutMs != 8000 {
		t.Fatalf("unexpected defaults: %+v", q)
	}

	empty := Query{Query: "   "}
	if err := empty.ApplyDefaults(); err == nil {
		t.Fatalf("expected empty query to fail")
	}

	badVert := Query{Query: "go", Vertical: "bogus"}
	if err := badVert.ApplyDefaults(); err == nil {
		t.Fatalf("expected bogus vertical to fail")
	}
}

func TestLookupPrefixConflictAndValid(t *testing.T) {
	t.Parallel()
	r := LookupRequest{Kind: LookupKindPackage, Target: "npm:vite"}
	if err := r.ApplyDefaults(); err != nil {
		t.Fatalf("npm prefix should parse: %v", err)
	}
	if r.Ecosystem != "npm" || r.Target != "vite" {
		t.Fatalf("got eco=%q target=%q", r.Ecosystem, r.Target)
	}

	conflict := LookupRequest{Kind: LookupKindPackage, Ecosystem: "pypi", Target: "npm:vite"}
	err := conflict.ApplyDefaults()
	if code, ok := serr.CodeOf(err); !ok || code != serr.CodeInvalidRequest {
		t.Fatalf("expected INVALID_REQUEST on conflict, got %v", err)
	}

	unsupported := LookupRequest{Kind: LookupKindPackage, Ecosystem: "rubygems", Target: "rails"}
	if err := unsupported.ApplyDefaults(); err == nil {
		t.Fatalf("expected rubygems to be rejected per m2")
	}
}

func TestBatchRequestDefaults(t *testing.T) {
	t.Parallel()
	b := BatchRequest{
		Queries: []BatchQueryItem{{Query: "  mcp sdk  "}},
	}
	if err := b.ApplyDefaults(true); err != nil {
		t.Fatalf("ApplyDefaults failed: %v", err)
	}
	if b.SpillToFiles == nil || !*b.SpillToFiles {
		t.Fatalf("expected SpillToFiles default true")
	}
	if b.MaxTotalChars != 80000 || b.MaxResults != 5 || b.TimeoutMs != 15000 {
		t.Fatalf("unexpected batch defaults: %+v", b)
	}
	if b.Queries[0].Query != "mcp sdk" {
		t.Fatalf("expected trimmed query, got %q", b.Queries[0].Query)
	}

	empty := BatchRequest{}
	if err := empty.ApplyDefaults(false); err == nil {
		t.Fatalf("expected empty batch to fail")
	}
}

// TestQueryLengthCountsCharactersNotBytes checks that a query, a batch query and a lookup target are limited to 512
// characters, so 200 Chinese characters (600 UTF-8 bytes) are accepted and 513 are refused.
func TestQueryLengthCountsCharactersNotBytes(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name    string
		text    string
		wantErr bool
	}{
		{name: "200 CJK characters, 600 bytes", text: strings.Repeat("日", 200)},
		{name: "512 CJK characters, 1536 bytes", text: strings.Repeat("日", 512)},
		{name: "513 CJK characters", text: strings.Repeat("日", 513), wantErr: true},
		{name: "512 ASCII characters", text: strings.Repeat("a", 512)},
		{name: "513 ASCII characters", text: strings.Repeat("a", 513), wantErr: true},
		{name: "512 emoji, 2048 bytes", text: strings.Repeat("🔎", 512)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			q := Query{Query: tt.text}
			batch := BatchRequest{Queries: []BatchQueryItem{{Query: tt.text}}}
			lookup := LookupRequest{Kind: LookupKindWiki, Target: tt.text}
			for label, err := range map[string]error{"search": q.ApplyDefaults(), "batch": batch.ApplyDefaults(false), "lookup": lookup.ApplyDefaults()} {
				if gotErr := err != nil; gotErr != tt.wantErr {
					t.Errorf("%s: error = %v, want error %v", label, err, tt.wantErr)
				}
				if err != nil && !strings.Contains(err.Error(), "512 characters") {
					t.Errorf("%s: error %q does not name the 512-character limit", label, err)
				}
			}
		})
	}
}
