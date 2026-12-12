package agentskill

import (
	"bytes"
	"strings"
	"testing"
)

func TestContentAndIsManaged(t *testing.T) {
	t.Parallel()
	content := Content()
	if len(content) == 0 {
		t.Fatal("Content() returned empty bytes")
	}
	if !IsManaged(content) {
		t.Fatal("IsManaged(Content()) = false, want true")
	}
	// Mutating returned slice must not mutate embedded content.
	content[0] = 'X'
	if !bytes.HasPrefix(Content(), []byte("---\n")) {
		t.Fatal("Content() mutated shared backing slice")
	}

	text := string(Content())
	for _, want := range []string{
		"name: webtile-search",
		ManagedMarker,
		"search",
		"search_batch",
		"lookup",
		"engines",
		"webtile-scrape",
		"webtile-focus",
		"webtile-track",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("SKILL.md missing %q", want)
		}
	}
}

func TestIsManagedRejectsForeignAndLateMarkers(t *testing.T) {
	t.Parallel()
	if IsManaged([]byte("# Custom skill\nNo marker here.\n")) {
		t.Fatal("IsManaged accepted unmarked content")
	}
	if !IsManaged([]byte("<!-- webtile-search:managed v1 -->\n# Custom\n")) {
		t.Fatal("IsManaged rejected versioned managed marker")
	}
	late := strings.Repeat("a", markerWindow+64) + "\n" + ManagedMarker + "\n"
	if IsManaged([]byte(late)) {
		t.Fatal("IsManaged accepted marker past markerWindow")
	}
}

func TestRenderCustomCommand(t *testing.T) {
	t.Parallel()
	if !bytes.Equal(Render(""), Content()) {
		t.Fatal("Render(\"\") should equal Content()")
	}
	if !bytes.Equal(Render("webtile-search"), Content()) {
		t.Fatal("Render(\"webtile-search\") should equal Content()")
	}
	custom := string(Render("/opt/bin/webtile-search"))
	if !strings.Contains(custom, "`/opt/bin/webtile-search`") {
		t.Fatalf("Render did not inject custom path:\n%s", custom)
	}
	if !IsManaged([]byte(custom)) {
		t.Fatal("custom rendered SKILL.md lost managed marker")
	}
}
