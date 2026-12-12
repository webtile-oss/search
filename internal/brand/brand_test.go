package brand

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestCatalogMatchesCatalogJSON(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("..", "..", "catalog.json"))
	if err != nil {
		t.Fatalf("read catalog.json: %v", err)
	}
	var doc struct {
		SchemaVersion int       `json:"schema_version"`
		Brand         string    `json:"brand"`
		Products      []Product `json:"products"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal catalog.json: %v", err)
	}
	if doc.SchemaVersion != 1 {
		t.Fatalf("unexpected schema_version %d", doc.SchemaVersion)
	}
	if doc.Brand != BrandName {
		t.Fatalf("brand mismatch: %q vs %q", doc.Brand, BrandName)
	}
	got := Catalog()
	if len(got) != 4 {
		t.Fatalf("brand.Catalog() len = %d, want 4", len(got))
	}
	if !reflect.DeepEqual(got, doc.Products) {
		t.Fatalf("brand.Catalog() drifted from catalog.json:\ngot:  %+v\nwant: %+v", got, doc.Products)
	}
}

func TestHelpers(t *testing.T) {
	t.Parallel()
	if got := EnvPrefix(); got != "WEBTILE_SEARCH_" {
		t.Fatalf("EnvPrefix = %q", got)
	}
	if got := ScrubEnvPrefix(); got != "WEBTILE_" {
		t.Fatalf("ScrubEnvPrefix = %q", got)
	}
	if got := EnvVar("AUTH_TOKEN"); got != "WEBTILE_SEARCH_AUTH_TOKEN" {
		t.Fatalf("EnvVar = %q", got)
	}
	if got := MCPServerName(); got != "webtile-search" {
		t.Fatalf("MCPServerName = %q", got)
	}
	if got := ToolTitle("Batch"); got != "Webtile Search Batch" {
		t.Fatalf("ToolTitle = %q", got)
	}
	if got := ToolTitle(""); got != "Webtile Search" {
		t.Fatalf("ToolTitle empty = %q", got)
	}
	if got := DirPath("/tmp-base", "cache.json"); got != filepath.Join("/tmp-base", "webtile", "search", "cache.json") {
		t.Fatalf("DirPath = %q", got)
	}
	if got := PoliteUserAgent("v0.1.0", ""); got != "webtile-search/v0.1.0 (+mailto:hello@webtile.sh; https://webtile.sh/search/)" {
		t.Fatalf("PoliteUserAgent default = %q", got)
	}
	if got := PoliteUserAgent("v0.1.0", "ops@example.org"); got != "webtile-search/v0.1.0 (+mailto:ops@example.org; https://webtile.sh/search/)" {
		t.Fatalf("PoliteUserAgent custom = %q", got)
	}
}
