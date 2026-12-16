package mcpserver

import (
	"strings"
	"testing"
)

// TestDefaultInstructionsFrontLoadTheTriggers checks that the first 220 characters of the server instructions name every
// tool and say when to use it. Codex 0.177 cuts the deferred tool summary at about 250 characters, so whatever comes
// later may never reach the model.
func TestDefaultInstructionsFrontLoadTheTriggers(t *testing.T) {
	t.Parallel()
	head := DefaultInstructions
	if len([]rune(head)) > 220 {
		head = string([]rune(head)[:220])
	}
	for _, want := range []string{ToolSearch, ToolSearchBatch, ToolLookup, ToolEngines, "web pages", "docs", "packages", "papers", "code", "GitHub repo", "DOI/arXiv"} {
		if !strings.Contains(head, want) {
			t.Errorf("the first 220 characters of the instructions lack %q:\n%s", want, head)
		}
	}
}
